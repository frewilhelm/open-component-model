// Package valuestemplate is a prototype for ADR 0035 review feedback: a Helm values template, carried
// in a signed label on the chart resource, whose ${...} CEL expressions read the location of the
// component's images after transfer. Generate derives such a template from a chart's default values.
// It is not wired into any controller or CLI.
package valuestemplate

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	ocmcel "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/cel"
	celconv "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/cel/conversion"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/cel/functions"
	ocifunctions "ocm.software/open-component-model/bindings/go/oci/cel/functions"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	LabelName    = "ocm.software/helm-values-template"
	LabelVersion = "v1"

	// ImageResourceType is the resource type that images and image() look up.
	ImageResourceType = "ociImage"

	// CostLimit bounds the runtime cost of each expression.
	CostLimit uint64 = 100_000

	imagesVar = "images"
	imageFunc = "image"

	// AnyImage is recorded in Result.Uses when an expression picks images without constant
	// arguments, for example images[someVar], size(images) or image(n).
	AnyImage = "*"
)

var (
	ErrUnknownImage   = errors.New("no image resource matches")
	ErrAmbiguousImage = errors.New("several image resources match")
	ErrInvalidLabel   = errors.New("invalid values template label")

	locationType = cel.MapType(cel.StringType, cel.StringType)
)

// Result is the rendered template.
type Result struct {
	// Values is the template with every expression replaced by its value.
	Values map[string]any
	// Uses maps the values path of every evaluated string to the images its expressions read.
	Uses map[string][]string
}

type labelValue struct {
	Template map[string]any `json:"template"`
}

// Render evaluates the values template on the chart resource identified by chart. It returns nil if
// the chart has no template label. component supplies the repository that localBlob images resolve
// against. Only the images an expression reads are resolved.
func Render(ctx context.Context, desc *descriptor.Descriptor, chart runtime.Identity, component *v1alpha1.ComponentInfo) (*Result, error) {
	tmpl, err := findTemplate(desc, chart)
	if err != nil || tmpl == nil {
		return nil, err
	}
	set := newImageSet(desc, component)
	env, err := newEnv(set)
	if err != nil {
		return nil, err
	}

	res := &Result{Uses: map[string][]string{}}
	out, err := walk(tmpl, nil, func(path string, segs []segment) (any, error) {
		prog, uses, err := compile(env, segs)
		if err != nil {
			return nil, err
		}
		if err := set.check(uses); err != nil {
			return nil, err
		}
		res.Uses[path] = useStrings(uses)
		images, err := set.imagesVar(uses)
		if err != nil {
			return nil, err
		}
		val, _, err := prog.ContextEval(ctx, map[string]any{imagesVar: images})
		if err != nil {
			return nil, err
		}
		return celconv.GoNativeType(val)
	})
	if err != nil {
		return nil, err
	}
	res.Values = out.(map[string]any)
	return res, nil
}

// Validate is the build-time check: every expression compiles and type-checks, and every image picked
// with constant arguments exists and is unambiguous. It resolves no access.
func Validate(desc *descriptor.Descriptor, chart runtime.Identity) error {
	tmpl, err := findTemplate(desc, chart)
	if err != nil || tmpl == nil {
		return err
	}
	set := newImageSet(desc, nil)
	env, err := newEnv(set)
	if err != nil {
		return err
	}
	var errs []error
	_, err = walk(tmpl, nil, func(path string, segs []segment) (any, error) {
		_, uses, err := compile(env, segs)
		if err == nil {
			err = set.check(uses)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
		}
		return nil, nil
	})
	return errors.Join(append(errs, err)...)
}

func findTemplate(desc *descriptor.Descriptor, chart runtime.Identity) (map[string]any, error) {
	var found *descriptor.Resource
	for i := range desc.Component.Resources {
		r := &desc.Component.Resources[i]
		if runtime.IdentitySubset(chart, r.ToIdentity()) {
			if found != nil {
				return nil, fmt.Errorf("chart identity %v matches several resources", chart)
			}
			found = r
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no resource matches chart identity %v", chart)
	}
	for _, l := range found.Labels {
		if l.Name != LabelName {
			continue
		}
		if !l.Signing {
			return nil, fmt.Errorf("%w: label %s must set signing: true", ErrInvalidLabel, LabelName)
		}
		if l.Version != LabelVersion {
			return nil, fmt.Errorf("%w: unsupported version %q of label %s", ErrInvalidLabel, l.Version, LabelName)
		}
		var v labelValue
		if err := json.Unmarshal(l.Value, &v); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidLabel, err)
		}
		if v.Template == nil {
			return nil, fmt.Errorf("%w: label %s has no template", ErrInvalidLabel, LabelName)
		}
		return v.Template, nil
	}
	return nil, nil
}

// imageUse is one image an expression reads: images["name"] / images.name (viaMap) or
// image("name", {selector}). dynamic means the arguments are not constants.
type imageUse struct {
	name     string
	selector runtime.Identity
	viaMap   bool
	dynamic  bool
}

func (u imageUse) String() string {
	if u.dynamic {
		return AnyImage
	}
	return u.name + selectorString(u.selector)
}

func selectorString(sel runtime.Identity) string {
	if len(sel) == 0 {
		return ""
	}
	parts := make([]string, 0, len(sel))
	for _, k := range slices.Sorted(maps.Keys(sel)) {
		parts = append(parts, k+"="+sel[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func useStrings(uses []imageUse) []string {
	set := map[string]struct{}{}
	for _, u := range uses {
		set[u.String()] = struct{}{}
	}
	return slices.Sorted(maps.Keys(set))
}

// imageSet holds the component's image resources and resolves their location after transfer on demand.
type imageSet struct {
	resources []*descriptor.Resource
	toOCI     func(ref.Val) ref.Val
	cache     map[*descriptor.Resource]map[string]string
}

func newImageSet(desc *descriptor.Descriptor, component *v1alpha1.ComponentInfo) *imageSet {
	s := &imageSet{cache: map[*descriptor.Resource]map[string]string{}}
	for i := range desc.Component.Resources {
		if r := &desc.Component.Resources[i]; r.Type == ImageResourceType {
			s.resources = append(s.resources, r)
		}
	}
	var opts []ocifunctions.Option
	if component != nil {
		opts = append(opts, ocifunctions.WithReferenceResolver(functions.LocalBlobResolver(component)))
	}
	s.toOCI = ocifunctions.BindingToOCI(opts...)
	return s
}

// pick returns the one image resource named name whose identity (extraIdentity and version)
// contains selector.
func (s *imageSet) pick(name string, selector runtime.Identity) (*descriptor.Resource, error) {
	var found []*descriptor.Resource
	for _, r := range s.resources {
		if r.Name == name && runtime.IdentitySubset(selector, r.ToIdentity()) {
			found = append(found, r)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("%w: %q%s", ErrUnknownImage, name, selectorString(selector))
	case 1:
		return found[0], nil
	}
	ids := make([]string, len(found))
	for i, r := range found {
		ids[i] = selectorString(r.ToIdentity())
	}
	return nil, fmt.Errorf("%w: %q%s matches %s; pick one with image(name, {...})",
		ErrAmbiguousImage, name, selectorString(selector), strings.Join(ids, ", "))
}

func (s *imageSet) check(uses []imageUse) error {
	for _, u := range uses {
		if u.dynamic {
			continue
		}
		if _, err := s.pick(u.name, u.selector); err != nil {
			return err
		}
	}
	return nil
}

// imagesVar builds the images variable for one expression: the names it reads, or every
// unambiguous name if it reads images dynamically.
func (s *imageSet) imagesVar(uses []imageUse) (map[string]map[string]string, error) {
	names := map[string]bool{}
	for _, u := range uses {
		if !u.viaMap {
			continue
		}
		if u.dynamic {
			for _, r := range s.resources {
				names[r.Name] = false
			}
			continue
		}
		names[u.name] = true
	}
	images := make(map[string]map[string]string, len(names))
	for name, required := range names {
		r, err := s.pick(name, nil)
		if err != nil {
			if required {
				return nil, err
			}
			continue // ambiguous names are only reachable through image()
		}
		loc, err := s.location(r)
		if err != nil {
			return nil, err
		}
		images[name] = loc
	}
	return images, nil
}

func (s *imageSet) celImage(name ref.Val, selector ref.Val) ref.Val {
	n, ok := name.Value().(string)
	if !ok {
		return types.NewErr("image(): name must be a string")
	}
	var sel runtime.Identity
	if selector != nil {
		native, err := selector.ConvertToNative(reflect.TypeFor[map[string]string]())
		if err != nil {
			return types.WrapErr(err)
		}
		sel = native.(map[string]string)
	}
	r, err := s.pick(n, sel)
	if err != nil {
		return types.WrapErr(err)
	}
	loc, err := s.location(r)
	if err != nil {
		return types.WrapErr(err)
	}
	return types.DefaultTypeAdapter.NativeToValue(loc)
}

// location is the image's location after transfer: the toOCI() map of its current access, the
// digest falling back to the descriptor digest, plus repositoryWithRegistry and imageReference.
func (s *imageSet) location(r *descriptor.Resource) (map[string]string, error) {
	if loc, ok := s.cache[r]; ok {
		return loc, nil
	}
	id := r.Name + selectorString(r.ExtraIdentity)
	raw, err := json.Marshal(r.Access, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("image %q: marshal access: %w", id, err)
	}
	var access map[string]any
	if err := json.Unmarshal(raw, &access); err != nil {
		return nil, fmt.Errorf("image %q: unmarshal access: %w", id, err)
	}
	val := s.toOCI(types.DefaultTypeAdapter.NativeToValue(access))
	if types.IsError(val) {
		return nil, fmt.Errorf("image %q: %v", id, val)
	}
	native, err := celconv.GoNativeType(val)
	if err != nil {
		return nil, fmt.Errorf("image %q: %w", id, err)
	}
	loc := map[string]string{}
	for k, v := range native.(map[string]any) {
		loc[k] = fmt.Sprint(v)
	}

	if r.Digest != nil && r.Digest.Value != "" {
		want := descriptorDigest(r.Digest)
		switch loc["digest"] {
		case "":
			loc["digest"] = want
		case want:
		default:
			return nil, fmt.Errorf("image %q: access digest %s disagrees with descriptor digest %s", id, loc["digest"], want)
		}
	}
	loc["repositoryWithRegistry"] = loc["repository"]
	if loc["registry"] != "" {
		loc["repositoryWithRegistry"] = loc["registry"] + "/" + loc["repository"]
	}
	full := loc["repositoryWithRegistry"]
	if loc["tag"] != "" {
		full += ":" + loc["tag"]
	}
	if loc["digest"] != "" {
		full += "@" + loc["digest"]
	}
	loc["imageReference"] = full
	s.cache[r] = loc
	return loc, nil
}

// descriptorDigest renders a descriptor digest as an OCI digest. OCM records the algorithm as
// SHA-256 and the value as bare hex.
func descriptorDigest(d *descriptor.Digest) string {
	if strings.Contains(d.Value, ":") {
		return d.Value
	}
	alg := strings.ToLower(strings.ReplaceAll(d.HashAlgorithm, "-", ""))
	return alg + ":" + d.Value
}

func newEnv(set *imageSet) (*cel.Env, error) {
	env, err := ocmcel.BaseEnv()
	if err != nil {
		return nil, err
	}
	return env.Extend(
		ocifunctions.ToOCI(),
		cel.Variable(imagesVar, cel.MapType(cel.StringType, locationType)),
		cel.Function(imageFunc,
			cel.Overload("image_string", []*cel.Type{cel.StringType}, locationType,
				cel.UnaryBinding(func(n ref.Val) ref.Val { return set.celImage(n, nil) })),
			cel.Overload("image_string_map", []*cel.Type{cel.StringType, cel.MapType(cel.StringType, cel.StringType)}, locationType,
				cel.BinaryBinding(set.celImage)),
		),
	)
}

// compile type-checks the expression for one string and returns the program and the images it reads.
func compile(env *cel.Env, segs []segment) (cel.Program, []imageUse, error) {
	expr, _ := toCEL(segs)
	checked, issues := env.Compile(expr)
	if issues.Err() != nil {
		return nil, nil, issues.Err()
	}
	prog, err := env.Program(checked, cel.CostLimit(CostLimit))
	if err != nil {
		return nil, nil, err
	}
	return prog, imageUses(checked), nil
}

func imageUses(checked *cel.Ast) []imageUse {
	var uses []imageUse
	root := ast.NavigateAST(checked.NativeRep())
	for _, e := range ast.MatchDescendants(root, ast.AllMatcher()) {
		switch e.Kind() {
		case ast.IdentKind:
			if e.AsIdent() == imagesVar {
				uses = append(uses, mapUse(e))
			}
		case ast.CallKind:
			if e.AsCall().FunctionName() == imageFunc {
				uses = append(uses, funcUse(e.AsCall()))
			}
		}
	}
	return uses
}

func mapUse(id ast.NavigableExpr) imageUse {
	dynamic := imageUse{viaMap: true, dynamic: true}
	parent, ok := id.Parent()
	if !ok {
		return dynamic
	}
	switch parent.Kind() {
	case ast.SelectKind:
		return imageUse{name: parent.AsSelect().FieldName(), viaMap: true}
	case ast.CallKind:
		call := parent.AsCall()
		if fn := call.FunctionName(); fn != operators.Index && fn != operators.OptIndex {
			return dynamic
		}
		args := call.Args()
		if len(args) == 2 && args[0].ID() == id.ID() {
			if name, ok := literalString(args[1]); ok {
				return imageUse{name: name, viaMap: true}
			}
		}
	}
	return dynamic
}

func funcUse(call ast.CallExpr) imageUse {
	dynamic := imageUse{dynamic: true}
	args := call.Args()
	name, ok := literalString(args[0])
	if !ok {
		return dynamic
	}
	use := imageUse{name: name}
	if len(args) == 2 {
		if args[1].Kind() != ast.MapKind {
			return dynamic
		}
		use.selector = runtime.Identity{}
		for _, entry := range args[1].AsMap().Entries() {
			k, okK := literalString(entry.AsMapEntry().Key())
			v, okV := literalString(entry.AsMapEntry().Value())
			if !okK || !okV {
				return dynamic
			}
			use.selector[k] = v
		}
	}
	return use
}

func literalString(e ast.Expr) (string, bool) {
	if e.Kind() != ast.LiteralKind {
		return "", false
	}
	s, ok := e.AsLiteral().Value().(string)
	return s, ok
}

type pathSeg struct {
	key   string
	index int
	isKey bool
}

// walk copies v, replacing every string that holds ${...} with eval's result. Map keys are never
// evaluated; $${ is a literal ${.
func walk(v any, path []pathSeg, eval func(path string, segs []segment) (any, error)) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, child := range t {
			r, err := walk(child, append(slices.Clone(path), pathSeg{key: k, isKey: true}), eval)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, child := range t {
			r, err := walk(child, append(slices.Clone(path), pathSeg{index: i}), eval)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case string:
		if !strings.Contains(t, exprStart) {
			return t, nil
		}
		p := renderPath(path)
		segs, err := splitExpressions(t)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		if !slices.ContainsFunc(segs, func(s segment) bool { return s.isExpr }) {
			return joinText(segs), nil
		}
		r, err := eval(p, segs)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		return r, nil
	default:
		return v, nil
	}
}

// renderPath uses the ADR's path form: dotted keys, [n] for list indexes, ["key"] for other keys.
func renderPath(path []pathSeg) string {
	var b strings.Builder
	for i, s := range path {
		switch {
		case !s.isKey:
			fmt.Fprintf(&b, "[%d]", s.index)
		case plainKey(s.key):
			if i > 0 {
				b.WriteByte('.')
			}
			b.WriteString(s.key)
		default:
			fmt.Fprintf(&b, "[%s]", strconv.Quote(s.key))
		}
	}
	return b.String()
}

func plainKey(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		letter := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 && !letter {
			return false
		}
		if !letter && c != '-' && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
