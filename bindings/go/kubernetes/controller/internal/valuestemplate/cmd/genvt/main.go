//go:build genvt

// Command genvt is a prototype: it reads a component constructor, loads every Helm chart it names
// (local path, oci:// helm input, or an OCI access), and prints the values template that
// valuestemplate.Generate derives from the chart's default values and the constructor's ociImage
// resources. Kustomize resources get the GenerateKustomize template. It writes nothing.
//
// With -transfer <registry/prefix> it also checks the template end to end: it moves every image to
// that prefix, puts the template in a signed label, runs Validate and Render as the controller would,
// renders the chart with Helm on the result, and lists every image: line of the manifests.
//
// It needs Helm's template engine, whose dependencies are not in go.mod, so it sits behind the genvt
// build tag. Build it against a scratch copy of go.mod:
//
//	cp go.mod /tmp/genvt.mod && cp go.sum /tmp/genvt.sum
//	go get -modfile=/tmp/genvt.mod helm.sh/helm/v4/pkg/engine@v4.3.2
//	go build -tags genvt -modfile=/tmp/genvt.mod -o genvt ./kubernetes/controller/internal/valuestemplate/cmd/genvt
//	./genvt [-transfer r.example/mirror] [-extra values.yaml] <constructor.yaml>
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"helm.sh/helm/v4/pkg/chart/common"
	chartutil "helm.sh/helm/v4/pkg/chart/common/util"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/engine"
	"helm.sh/helm/v4/pkg/registry"
	"sigs.k8s.io/yaml"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/valuestemplate"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var extraFile string

type constructor struct {
	Components []struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Resources []struct {
			Name          string            `json:"name"`
			Version       string            `json:"version"`
			Type          string            `json:"type"`
			ExtraIdentity map[string]string `json:"extraIdentity"`
			Access        map[string]any    `json:"access"`
			Input         map[string]any    `json:"input"`
		} `json:"resources"`
	} `json:"components"`
}

func main() {
	transfer := flag.String("transfer", "", "registry/prefix to move the images to, then render the chart")
	flag.StringVar(&extraFile, "extra", "", "YAML merged into every generated Helm template, as an author would add by hand")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: genvt [-transfer registry/prefix] <component-constructor.yaml>")
		os.Exit(2)
	}
	if err := run(flag.Arg(0), *transfer); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(path, transfer string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var c constructor
	if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(raw))), &c); err != nil {
		return fmt.Errorf("parse constructor: %w", err)
	}
	dir := filepath.Dir(path)

	for _, comp := range c.Components {
		// The descriptor the generator sees: every ociImage with its reference before transfer.
		desc := &descriptor.Descriptor{}
		desc.Component.Name, desc.Component.Version = comp.Name, comp.Version
		for _, r := range comp.Resources {
			if r.Type != valuestemplate.ImageResourceType {
				continue
			}
			ref, _ := r.Access["imageReference"].(string)
			desc.Component.Resources = append(desc.Component.Resources, imageResource(r.Name, r.Version, ref, r.ExtraIdentity))
		}

		for _, r := range comp.Resources {
			var gen *valuestemplate.Generated
			var ch *chart.Chart
			switch {
			case r.Type == "helmChart":
				var src string
				ch, src, err = loadChart(dir, r.Access, r.Input)
				if err != nil {
					fmt.Printf("# %s / %s: %v\n\n", comp.Name, r.Name, err)
					continue
				}
				defaults, err := chartutil.CoalesceValues(ch, nil) // parent values plus every subchart's
				if err != nil {
					return fmt.Errorf("%s: coalesce values: %w", r.Name, err)
				}
				gen, err = valuestemplate.Generate(defaults.AsMap(), desc)
				if err != nil {
					return fmt.Errorf("%s: %w", r.Name, err)
				}
				if extraFile != "" {
					extra, err := os.ReadFile(extraFile)
					if err != nil {
						return err
					}
					var m map[string]any
					if err := yaml.Unmarshal(extra, &m); err != nil {
						return fmt.Errorf("parse -extra: %w", err)
					}
					gen.Template = chartutil.MergeTables(gen.Template, m)
				}
				fmt.Printf("# %s / %s (helm chart %s %s from %s, %d subcharts)\n", comp.Name, r.Name, ch.Name(), ch.Metadata.Version, src, len(ch.Dependencies()))
			case strings.Contains(strings.ToLower(r.Type), "kustomiz"):
				gen, err = valuestemplate.GenerateKustomize(desc)
				if err != nil {
					return fmt.Errorf("%s: %w", r.Name, err)
				}
				fmt.Printf("# %s / %s (kustomize)\n", comp.Name, r.Name)
			default:
				continue
			}
			out, err := yaml.Marshal(gen.Template)
			if err != nil {
				return err
			}
			for _, w := range gen.Warnings {
				fmt.Printf("# warning: %s\n", w)
			}
			fmt.Printf("%s\n", out)

			if transfer != "" && ch != nil {
				if err := check(desc, r.Name, gen.Template, ch, transfer); err != nil {
					return fmt.Errorf("%s: %w", r.Name, err)
				}
			}
		}
	}
	return nil
}

// check moves every image to prefix, renders the template as the controller would, and renders the
// chart with Helm on the result.
func check(desc *descriptor.Descriptor, chartName string, tmpl map[string]any, ch *chart.Chart, prefix string) error {
	value, err := json.Marshal(map[string]any{"template": tmpl})
	if err != nil {
		return err
	}
	chartRes := descriptor.Resource{Type: "helmChart", Access: ociAccess("example.org/chart:1.0.0")}
	chartRes.Name, chartRes.Version = chartName, "1.0.0"
	chartRes.Labels = []descriptor.Label{{Name: valuestemplate.LabelName, Version: valuestemplate.LabelVersion, Signing: true, Value: value}}

	moved := &descriptor.Descriptor{}
	moved.Component = desc.Component
	moved.Component.Resources = []descriptor.Resource{chartRes}
	for _, r := range desc.Component.Resources {
		ref := r.Access.(*ociaccessv1.OCIImage).ImageReference
		moved.Component.Resources = append(moved.Component.Resources, imageResource(r.Name, r.Version, relocate(ref, prefix), r.ExtraIdentity))
	}
	id := runtime.Identity{descriptor.IdentityAttributeName: chartName}
	if err := valuestemplate.Validate(moved, id); err != nil {
		return fmt.Errorf("validate: %w", err)
	}
	info := &v1alpha1.ComponentInfo{
		RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(`{"type":"OCIRepository/v1","baseUrl":"https://` + prefix + `"}`)},
		Component:      desc.Component.Name, Version: desc.Component.Version,
	}
	res, err := valuestemplate.Render(context.Background(), moved, id, info)
	if err != nil {
		return fmt.Errorf("render: %w", err)
	}
	vals, err := chartutil.ToRenderValues(ch, res.Values, common.ReleaseOptions{Name: "rel", Namespace: "default"}, common.DefaultCapabilities)
	if err != nil {
		return fmt.Errorf("helm values: %w", err)
	}
	manifests, err := engine.Render(ch, vals)
	if err != nil {
		return fmt.Errorf("helm render: %w", err)
	}
	fmt.Printf("# after transfer to %s, helm renders these images:\n", prefix)
	var lines []string
	for name, m := range manifests {
		for _, l := range strings.Split(m, "\n") {
			if t := strings.TrimSpace(l); strings.HasPrefix(t, "image:") || strings.HasPrefix(t, "- image:") {
				lines = append(lines, fmt.Sprintf("#   %-60s %s", filepath.Base(name), strings.TrimPrefix(t, "- ")))
			}
		}
	}
	slices.Sort(lines)
	fmt.Println(strings.Join(lines, "\n"))
	fmt.Println()
	return nil
}

// relocate keeps the repository path and tag of ref and replaces its registry with prefix, the way
// a transfer to an OCI registry does.
func relocate(ref, prefix string) string {
	first, rest, ok := strings.Cut(ref, "/")
	switch {
	case !ok:
		ref = "library/" + ref
	case strings.ContainsAny(first, ".:") || first == "localhost":
		ref = rest
	}
	return prefix + "/" + ref
}

func imageResource(name, version, ref string, extra map[string]string) descriptor.Resource {
	r := descriptor.Resource{Type: valuestemplate.ImageResourceType, Access: ociAccess(ref)}
	r.Name, r.Version, r.ExtraIdentity = name, version, extra
	return r
}

func ociAccess(ref string) *ociaccessv1.OCIImage {
	return &ociaccessv1.OCIImage{Type: runtime.NewVersionedType(ociaccessv1.OCIImageType, "v1"), ImageReference: ref}
}

func loadChart(dir string, access, input map[string]any) (*chart.Chart, string, error) {
	if input != nil {
		if p, ok := input["path"].(string); ok && p != "" {
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			ch, err := loader.Load(p)
			return ch, p, err
		}
		repo, _ := input["helmRepository"].(string)
		if ref, ok := strings.CutPrefix(repo, "oci://"); ok {
			if v, _ := input["version"].(string); v != "" && !strings.Contains(ref[strings.LastIndex(ref, "/")+1:], ":") {
				ref += ":" + v
			}
			return pull(ref)
		}
		return nil, "", fmt.Errorf("helm input %v is not supported by this prototype", input)
	}
	if ref, ok := access["imageReference"].(string); ok && ref != "" {
		return pull(ref)
	}
	return nil, "", fmt.Errorf("access %v is not supported by this prototype", access)
}

func pull(ref string) (*chart.Chart, string, error) {
	cred := filepath.Join(os.TempDir(), "genvt-registry.json") // never read the user's helm credentials
	client, err := registry.NewClient(registry.ClientOptCredentialsFile(cred), registry.ClientOptWriter(os.Stderr))
	if err != nil {
		return nil, "", err
	}
	res, err := client.Pull(ref)
	if err != nil {
		return nil, "", fmt.Errorf("pull %s: %w", ref, err)
	}
	ch, err := loader.LoadArchive(bytes.NewReader(res.Chart.Data))
	return ch, "oci://" + ref, err
}
