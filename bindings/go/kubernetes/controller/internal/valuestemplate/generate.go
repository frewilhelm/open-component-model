package valuestemplate

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Generated is a values template derived from a chart's default values.
type Generated struct {
	// Template sets only the image keys the chart's defaults declare. A list that holds an image is
	// copied whole, because Helm replaces lists instead of merging them.
	Template map[string]any
	// Warnings lists image references that were left out.
	Warnings []string
}

// coords is an image reference with Docker's normalization: docker.io for Docker Hub, library/ for
// its single-segment names.
type coords struct {
	host, repository, tag, digest string
}

func (c coords) name() string { return c.host + "/" + c.repository }

type candidate struct {
	resource *descriptor.Resource
	coords   coords
}

type generator struct {
	candidates []candidate
	nameCount  map[string]int
	warnings   []string
}

// Generate walks the chart's default values, matches every image reference to an ociImage resource
// by its access reference (registry and repository; an exact tag wins among several), and writes an
// expression for each image key the defaults declare. It is the template counterpart of
// `ocm add cv --localize-hints` in ADR 0035; subcharts are not walked.
func Generate(defaults map[string]any, desc *descriptor.Descriptor) (*Generated, error) {
	g, err := newGenerator(desc)
	if err != nil {
		return nil, err
	}
	out, _ := g.walk(defaults, nil, false)
	tmpl, _ := out.(map[string]any)
	if tmpl == nil {
		tmpl = map[string]any{}
	}
	return &Generated{Template: tmpl, Warnings: g.warnings}, nil
}

// GenerateKustomize writes a template for a Kustomize deploy resource: one images entry per image
// resource, named by its reference before transfer (as the manifests use it), with the location after
// transfer as CEL. It reads no manifests. Docker Hub images get one entry per common spelling,
// because Kustomize matches names literally.
func GenerateKustomize(desc *descriptor.Descriptor) (*Generated, error) {
	g, err := newGenerator(desc)
	if err != nil {
		return nil, err
	}
	byName := map[string][]candidate{}
	for _, c := range g.candidates {
		byName[c.coords.name()] = append(byName[c.coords.name()], c)
	}
	var images []any
	for _, c := range g.candidates {
		if same := byName[c.coords.name()]; len(same) > 1 {
			if same[0].resource == c.resource {
				g.warnings = append(g.warnings, fmt.Sprintf("%s: %d image resources share this name; Kustomize cannot tell them apart, none is localized", c.coords.name(), len(same)))
			}
			continue
		}
		x := g.ref(c.resource)
		for _, name := range spellings(c.coords) {
			images = append(images, map[string]any{
				"name":    name,
				"newName": "${" + x + ".repositoryWithRegistry}",
				"newTag":  "${" + x + ".tag}",
				"digest":  "${" + x + ".digest}",
			})
		}
	}
	return &Generated{Template: map[string]any{"images": images}, Warnings: g.warnings}, nil
}

func spellings(c coords) []string {
	if c.host != "docker.io" {
		return []string{c.name()}
	}
	short, official := strings.CutPrefix(c.repository, "library/")
	if !official {
		return []string{c.repository, "docker.io/" + c.repository}
	}
	return []string{short, c.repository, "docker.io/" + short, "docker.io/" + c.repository}
}

func newGenerator(desc *descriptor.Descriptor) (*generator, error) {
	g := &generator{nameCount: map[string]int{}}
	for i := range desc.Component.Resources {
		r := &desc.Component.Resources[i]
		if r.Type != ImageResourceType {
			continue
		}
		g.nameCount[r.Name]++
		ref, err := imageReference(r)
		if err != nil {
			return nil, err
		}
		if ref == "" {
			g.warnings = append(g.warnings, fmt.Sprintf("image %q has no reference (added by value?); write its entry by hand", r.Name))
			continue
		}
		c, ok := parseImage(ref)
		if !ok {
			return nil, fmt.Errorf("image %q: cannot parse reference %q", r.Name, ref)
		}
		g.candidates = append(g.candidates, candidate{resource: r, coords: c})
	}
	return g, nil
}

func imageReference(r *descriptor.Resource) (string, error) {
	raw, err := json.Marshal(r.Access, runtime.JSONOptions)
	if err != nil {
		return "", fmt.Errorf("image %q: marshal access: %w", r.Name, err)
	}
	var access struct {
		ImageReference string `json:"imageReference"`
	}
	if err := json.Unmarshal(raw, &access); err != nil {
		return "", fmt.Errorf("image %q: unmarshal access: %w", r.Name, err)
	}
	return access.ImageReference, nil
}

// walk returns the template for v and whether it holds an expression. Inside a list every value is
// copied, with ${ escaped, so the list Helm receives is complete.
func (g *generator) walk(v any, path []pathSeg, inList bool) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		if repoKey, ok := blockKey(t); ok {
			if block, isImage := g.block(t, repoKey, path); isImage {
				switch {
				case block == nil && inList:
					return copyEscaped(t), false
				case block == nil:
					return nil, false
				case !inList:
					return block, true
				}
				full := copyEscaped(t).(map[string]any)
				maps.Copy(full, block)
				return full, true
			}
		}
		out := map[string]any{}
		changed := false
		for _, k := range slices.Sorted(maps.Keys(t)) {
			child, ok := g.walk(t[k], append(slices.Clone(path), pathSeg{key: k, isKey: true}), inList)
			if ok || inList {
				out[k] = child
			}
			changed = changed || ok
		}
		if !changed && !inList {
			return nil, false
		}
		return out, changed
	case []any:
		out := make([]any, len(t))
		changed := false
		for i, child := range t {
			c, ok := g.walk(child, append(slices.Clone(path), pathSeg{index: i}), true)
			out[i] = c
			changed = changed || ok
		}
		if !changed && !inList {
			return nil, false
		}
		return out, changed
	case string:
		if strings.Contains(t, "/") {
			if c, ok := parseImage(t); ok {
				if r := g.match(c, renderPath(path), t); r != nil {
					return "${" + g.ref(r) + ".imageReference}", true
				}
			}
		}
		if inList {
			return EscapeLiteral(t), false
		}
		return nil, false
	default:
		if inList {
			return v, false
		}
		return nil, false
	}
}

// blockKey reports whether m is an image block: a map with a repository or image string.
func blockKey(m map[string]any) (string, bool) {
	for _, k := range []string{"repository", "image"} {
		if _, ok := m[k].(string); ok {
			return k, true
		}
	}
	return "", false
}

// block writes expressions for the image keys that block declares, in the shapes of the ADR's
// helmValues roles. isImage reports whether block parses as an image reference; the template is nil
// if no resource matches it.
func (g *generator) block(block map[string]any, repoKey string, path []pathSeg) (tmpl map[string]any, isImage bool) {
	registry, hasRegistry := block["registry"].(string)
	full := block[repoKey].(string)
	if hasRegistry && registry != "" {
		full = registry + "/" + full
	}
	c, ok := parseImage(full)
	if !ok {
		return nil, false
	}
	_, hasTag := block["tag"]
	_, hasDigest := block["digest"]
	shown := full
	if hasTag {
		c.tag = scalarString(block["tag"])
		if c.tag != "" {
			shown += ":" + c.tag
		}
	}
	if d, ok := block["digest"].(string); ok && d != "" {
		c.digest = d
		shown += "@" + d
	}
	r := g.match(c, renderPath(path), shown)
	if r == nil {
		return nil, true
	}
	x := g.ref(r)

	repoField := "repositoryWithRegistry"
	out := map[string]any{}
	if hasRegistry {
		repoField = "repository"
		out["registry"] = "${" + x + ".registry}"
	}
	switch {
	case hasTag:
		out[repoKey] = "${" + x + "." + repoField + "}"
		out["tag"] = "${" + x + ".tag}"
	case !hasDigest && !hasRegistry:
		out[repoKey] = "${" + x + ".imageReference}"
	default:
		out[repoKey] = fmt.Sprintf(`${%s.%s + (%s.tag == "" ? "" : ":" + %s.tag)}`, x, repoField, x, x)
	}
	if hasDigest {
		out["digest"] = "${" + x + ".digest}"
	}
	return out, true
}

func (g *generator) match(c coords, path, value string) *descriptor.Resource {
	var same []candidate
	for _, cand := range g.candidates {
		if cand.coords.name() == c.name() {
			same = append(same, cand)
		}
	}
	if len(same) > 1 {
		exact := slices.DeleteFunc(slices.Clone(same), func(cand candidate) bool {
			return cand.coords.tag != c.tag || (c.digest != "" && cand.coords.digest != c.digest)
		})
		if len(exact) == 1 {
			return exact[0].resource
		}
	}
	switch len(same) {
	case 0:
		g.warnings = append(g.warnings, fmt.Sprintf("%s: %s matches no image resource", path, value))
		return nil
	case 1:
		return same[0].resource
	}
	g.warnings = append(g.warnings, fmt.Sprintf("%s: %s matches several image resources and none exactly", path, value))
	return nil
}

// ref is the CEL expression that picks r: images["name"] if the name is unique, otherwise
// image("name", {...}) with its extraIdentity (or version).
func (g *generator) ref(r *descriptor.Resource) string {
	if g.nameCount[r.Name] == 1 {
		return "images[" + strconv.Quote(r.Name) + "]"
	}
	sel := maps.Clone(r.ExtraIdentity)
	if len(sel) == 0 {
		sel = runtime.Identity{descriptor.IdentityAttributeVersion: r.Version}
	}
	parts := make([]string, 0, len(sel))
	for _, k := range slices.Sorted(maps.Keys(sel)) {
		parts = append(parts, strconv.Quote(k)+": "+strconv.Quote(sel[k]))
	}
	return fmt.Sprintf("%s(%s, {%s})", imageFunc, strconv.Quote(r.Name), strings.Join(parts, ", "))
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		return fmt.Sprint(t)
	}
}

func copyEscaped(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, c := range t {
			out[k] = copyEscaped(c)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, c := range t {
			out[i] = copyEscaped(c)
		}
		return out
	case string:
		return EscapeLiteral(t)
	default:
		return v
	}
}

// parseImage parses an image reference with Docker's rules. It rejects URLs, text with spaces, and
// names that are not valid repository paths.
func parseImage(s string) (coords, bool) {
	if s == "" || strings.Contains(s, "://") || strings.ContainsAny(s, " \t\n") {
		return coords{}, false
	}
	var c coords
	if name, digest, ok := strings.Cut(s, "@"); ok {
		s, c.digest = name, digest
	}
	if i := strings.LastIndex(s, ":"); i > strings.LastIndex(s, "/") {
		s, c.tag = s[:i], s[i+1:]
	}
	first, rest, hasSlash := strings.Cut(s, "/")
	if hasSlash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		c.host, c.repository = first, rest
	} else {
		c.host, c.repository = "docker.io", s
	}
	switch c.host {
	case "index.docker.io", "registry-1.docker.io":
		c.host = "docker.io"
	}
	if c.host == "docker.io" && !strings.Contains(c.repository, "/") {
		c.repository = "library/" + c.repository
	}
	for _, r := range c.repository {
		valid := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-/", r)
		if !valid {
			return coords{}, false
		}
	}
	// Paths such as "/" or "/data/cert" have empty segments; repository paths never do.
	return c, !slices.Contains(strings.Split(c.repository, "/"), "")
}
