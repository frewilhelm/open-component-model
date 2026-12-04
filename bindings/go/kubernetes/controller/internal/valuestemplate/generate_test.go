package valuestemplate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// chartDefaults mixes the shapes ADR 0035's generator handles.
const chartDefaults = `
replicaCount: 1
image:                        # podinfo style: repository + tag
  repository: ghcr.io/stefanprodan/podinfo
  tag: 6.9.0                  # differs from the resource's tag, still the only candidate
  pullPolicy: IfNotPresent
redis:
  image:                      # Bitnami style: registry + repository + tag + digest
    registry: docker.io
    repository: bitnami/redis
    tag: 7.4.1
    digest: ""
proxy:
  image: nginx:1.27           # Docker Hub short name, no tag key
agent:
  image:                      # two resources share this repository; the tag picks amd64
    repository: registry.example.org/agent
    tag: 1.0.0-amd64
workers:                      # Helm replaces lists, so the whole list must be in the template
- name: w1
  image: ghcr.io/acme/worker:2.0
  command: [sh, -c, 'echo ${HOME}']
- name: w2
  image: ghcr.io/acme/worker:2.0
unknown:
  image: quay.io/other/thing:1.0
chartRepo:
  repository: https://charts.example.org   # not an image
username: postgres
redisHost: redis:6379
`

// generatedTemplate is what Generate is expected to write for chartDefaults.
const generatedTemplate = `
image:
  repository: ${images["podinfo-image"].repositoryWithRegistry}
  tag: ${images["podinfo-image"].tag}
redis:
  image:
    registry: ${images["redis"].registry}
    repository: ${images["redis"].repository}
    tag: ${images["redis"].tag}
    digest: ${images["redis"].digest}
proxy:
  image: ${images["nginx"].imageReference}
agent:
  image:
    repository: '${image("agent", {"architecture": "amd64"}).repositoryWithRegistry}'  # quoted: ': ' inside
    tag: '${image("agent", {"architecture": "amd64"}).tag}'
workers:
- name: w1
  image: ${images["worker"].imageReference}
  command: [sh, -c, 'echo $${HOME}']
- name: w2
  image: ${images["worker"].imageReference}
`

func buildDescriptor(refs map[string]string) []descriptor.Resource {
	return []descriptor.Resource{
		image("podinfo-image", refs["podinfo"], nil),
		image("redis", refs["redis"], nil),
		image("nginx", refs["nginx"], nil),
		image("agent", refs["agent-amd64"], runtime.Identity{"architecture": "amd64"}),
		image("agent", refs["agent-arm64"], runtime.Identity{"architecture": "arm64"}),
		image("worker", refs["worker"], nil),
	}
}

var (
	originalRefs = map[string]string{
		"podinfo":     "ghcr.io/stefanprodan/podinfo:6.9.1",
		"redis":       "docker.io/bitnami/redis:7.4.1",
		"nginx":       "docker.io/library/nginx:1.27",
		"agent-amd64": "registry.example.org/agent:1.0.0-amd64",
		"agent-arm64": "registry.example.org/agent:1.0.0-arm64",
		"worker":      "ghcr.io/acme/worker:2.0",
	}
	transferredRefs = map[string]string{
		"podinfo":     "registry.example.com/mirror/stefanprodan/podinfo:6.9.1@" + podinfoDigest,
		"redis":       "registry.example.com/mirror/bitnami/redis:7.4.1",
		"nginx":       "registry.example.com/mirror/library/nginx:1.27",
		"agent-amd64": "registry.example.com/mirror/agent:1.0.0-amd64",
		"agent-arm64": "registry.example.com/mirror/agent:1.0.0-arm64",
		"worker":      "registry.example.com/mirror/acme/worker:2.0@" + redisDigest,
	}
)

// TestGenerateRoundTrip builds the component (generate the template from the chart's defaults and
// validate it), transfers it (rewrite every image access), and deploys it (render).
func TestGenerateRoundTrip(t *testing.T) {
	var defaults map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(chartDefaults), &defaults))

	// Build time.
	gen, err := Generate(defaults, desc(buildDescriptor(originalRefs)...))
	require.NoError(t, err)

	var want map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(generatedTemplate), &want))
	assert.Equal(t, want, gen.Template)
	assert.Equal(t, []string{"unknown: quay.io/other/thing:1.0 matches no image resource"}, gen.Warnings)

	tmplYAML, err := yaml.Marshal(gen.Template)
	require.NoError(t, err)
	t.Logf("generated template:\n%s", tmplYAML)

	built := desc(append([]descriptor.Resource{chart(t, string(tmplYAML))}, buildDescriptor(originalRefs)...)...)
	require.NoError(t, Validate(built, chartID))

	// Transfer rewrites the accesses; the signed label stays as built.
	transferred := desc(append([]descriptor.Resource{built.Component.Resources[0]}, buildDescriptor(transferredRefs)...)...)

	// Deploy time.
	res, err := Render(t.Context(), transferred, chartID, component())
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"image": map[string]any{
			"repository": "registry.example.com/mirror/stefanprodan/podinfo",
			"tag":        "6.9.1", // the chart has no digest key, so the digest is dropped
		},
		"redis": map[string]any{"image": map[string]any{
			"registry":   "registry.example.com",
			"repository": "mirror/bitnami/redis",
			"tag":        "7.4.1",
			"digest":     "",
		}},
		"proxy": map[string]any{"image": "registry.example.com/mirror/library/nginx:1.27"},
		"agent": map[string]any{"image": map[string]any{
			"repository": "registry.example.com/mirror/agent",
			"tag":        "1.0.0-amd64",
		}},
		"workers": []any{
			map[string]any{
				"name":    "w1",
				"image":   "registry.example.com/mirror/acme/worker:2.0@" + redisDigest,
				"command": []any{"sh", "-c", "echo ${HOME}"},
			},
			map[string]any{"name": "w2", "image": "registry.example.com/mirror/acme/worker:2.0@" + redisDigest},
		},
	}, res.Values)
}

func TestGenerateAmbiguous(t *testing.T) {
	d := desc(buildDescriptor(originalRefs)...)
	gen, err := Generate(map[string]any{"agent": map[string]any{
		"image": map[string]any{"repository": "registry.example.org/agent", "tag": "latest"},
	}}, d)
	require.NoError(t, err)
	assert.Empty(t, gen.Template)
	assert.Equal(t, []string{"agent.image: registry.example.org/agent:latest matches several image resources and none exactly"}, gen.Warnings)
}

func TestParseImage(t *testing.T) {
	tests := []struct {
		in   string
		want coords
		ok   bool
	}{
		{in: "nginx", want: coords{host: "docker.io", repository: "library/nginx"}, ok: true},
		{in: "nginx:1.27", want: coords{host: "docker.io", repository: "library/nginx", tag: "1.27"}, ok: true},
		{in: "bitnami/redis", want: coords{host: "docker.io", repository: "bitnami/redis"}, ok: true},
		{in: "registry-1.docker.io/bitnami/redis", want: coords{host: "docker.io", repository: "bitnami/redis"}, ok: true},
		{in: "localhost:5000/a/b:1@sha256:abc", want: coords{host: "localhost:5000", repository: "a/b", tag: "1", digest: "sha256:abc"}, ok: true},
		{in: "https://charts.example.org", ok: false},
		{in: "Not An Image", ok: false},
		{in: "/", ok: false},          // podinfo: ingress.hosts[0].paths[0].path
		{in: "/data/cert", ok: false}, // podinfo: tls.certPath
		{in: "a//b", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, ok := parseImage(tt.in)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func kustomizeEntry(name, x string) map[string]any {
	return map[string]any{
		"name":    name,
		"newName": "${" + x + ".repositoryWithRegistry}",
		"newTag":  "${" + x + ".tag}",
		"digest":  "${" + x + ".digest}",
	}
}

// TestGenerateKustomizeRoundTrip builds, transfers and renders a Kustomize template, then runs the
// rendered images through kustomize itself.
func TestGenerateKustomizeRoundTrip(t *testing.T) {
	gen, err := GenerateKustomize(desc(buildDescriptor(originalRefs)...))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"images": []any{
		kustomizeEntry("ghcr.io/stefanprodan/podinfo", `images["podinfo-image"]`),
		kustomizeEntry("bitnami/redis", `images["redis"]`),
		kustomizeEntry("docker.io/bitnami/redis", `images["redis"]`),
		kustomizeEntry("nginx", `images["nginx"]`),
		kustomizeEntry("library/nginx", `images["nginx"]`),
		kustomizeEntry("docker.io/nginx", `images["nginx"]`),
		kustomizeEntry("docker.io/library/nginx", `images["nginx"]`),
		kustomizeEntry("ghcr.io/acme/worker", `images["worker"]`),
	}}, gen.Template)
	assert.Equal(t, []string{
		"registry.example.org/agent: 2 image resources share this name; Kustomize cannot tell them apart, none is localized",
	}, gen.Warnings)

	tmplYAML, err := yaml.Marshal(gen.Template)
	require.NoError(t, err)
	t.Logf("generated template:\n%s", tmplYAML)

	manifests := chart(t, string(tmplYAML))
	manifests.Name, manifests.Version, manifests.Type = "manifests", "1.0.0", "kustomization"
	manifestsID := runtime.Identity{descriptor.IdentityAttributeName: "manifests"}

	built := desc(append([]descriptor.Resource{manifests}, buildDescriptor(originalRefs)...)...)
	require.NoError(t, Validate(built, manifestsID))

	transferred := desc(append([]descriptor.Resource{manifests}, buildDescriptor(transferredRefs)...)...)
	res, err := Render(t.Context(), transferred, manifestsID, component())
	require.NoError(t, err)
	rendered, err := yaml.Marshal(res.Values)
	require.NoError(t, err)
	t.Logf("rendered:\n%s", rendered)

	out := runKustomize(t, string(rendered), []string{
		"ghcr.io/stefanprodan/podinfo:6.9.1",
		"bitnami/redis:7.4.1",
		"nginx:1.27",
		"docker.io/library/nginx:1.27",
		"ghcr.io/acme/worker:2.0",
		"registry.example.org/agent:1.0.0-amd64",
	})
	assert.Equal(t, []string{
		"registry.example.com/mirror/stefanprodan/podinfo:6.9.1@" + podinfoDigest,
		"registry.example.com/mirror/bitnami/redis:7.4.1", // digest "" is treated as unset
		"registry.example.com/mirror/library/nginx:1.27",
		"registry.example.com/mirror/library/nginx:1.27",
		"registry.example.com/mirror/acme/worker:2.0@" + redisDigest,
		"registry.example.org/agent:1.0.0-amd64", // shared repository: left alone, with a build-time warning
	}, out)
}

// runKustomize builds a Deployment with one container per image and the given images block, and
// returns the resulting container images.
func runKustomize(t *testing.T, imagesYAML string, images []string) []string {
	t.Helper()
	fs := filesys.MakeFsInMemory()
	var containers strings.Builder
	for i, img := range images {
		fmt.Fprintf(&containers, "      - name: c%d\n        image: %s\n", i, img)
	}
	require.NoError(t, fs.WriteFile("/app/deployment.yaml", []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: app
spec:
  template:
    spec:
      containers:
`+containers.String())))
	require.NoError(t, fs.WriteFile("/app/kustomization.yaml", []byte("resources: [deployment.yaml]\n"+imagesYAML)))
	resMap, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).Run(fs, "/app")
	require.NoError(t, err)
	obj, err := resMap.Resources()[0].Map()
	require.NoError(t, err)
	var got []string
	for _, c := range obj["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any) {
		got = append(got, c.(map[string]any)["image"].(string))
	}
	return got
}
