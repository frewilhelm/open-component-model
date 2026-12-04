package valuestemplate

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	podinfoDigest = "sha256:262578cde928d5c9eba3bce079976444f624c13ed0afb741d90d5423877496cb"
	redisDigest   = "sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
)

var chartID = runtime.Identity{descriptor.IdentityAttributeName: "chart"}

func ociImage(ref string) *ociaccessv1.OCIImage {
	return &ociaccessv1.OCIImage{
		Type:           runtime.NewVersionedType(ociaccessv1.OCIImageType, "v1"),
		ImageReference: ref,
	}
}

func image(name, ref string, extra runtime.Identity) descriptor.Resource {
	r := descriptor.Resource{Type: ImageResourceType, Access: ociImage(ref)}
	r.Name, r.Version, r.ExtraIdentity = name, "1.0.0", extra
	return r
}

func chart(t *testing.T, tmplYAML string, mutate ...func(*descriptor.Label)) descriptor.Resource {
	t.Helper()
	r := descriptor.Resource{Type: "helmChart", Access: ociImage("ghcr.io/stefanprodan/charts/podinfo:6.9.1")}
	r.Name, r.Version = "chart", "6.9.1"
	if tmplYAML == "" {
		return r
	}
	var tmpl any
	require.NoError(t, yaml.Unmarshal([]byte(tmplYAML), &tmpl))
	value, err := yaml.Marshal(map[string]any{"template": tmpl})
	require.NoError(t, err)
	value, err = yaml.YAMLToJSON(value)
	require.NoError(t, err)
	l := descriptor.Label{Name: LabelName, Version: LabelVersion, Signing: true, Value: value}
	for _, m := range mutate {
		m(&l)
	}
	r.Labels = []descriptor.Label{l}
	return r
}

func desc(resources ...descriptor.Resource) *descriptor.Descriptor {
	d := &descriptor.Descriptor{}
	d.Component.Name, d.Component.Version = "acme.org/podinfo", "6.9.1"
	d.Component.Resources = resources
	return d
}

func component() *v1alpha1.ComponentInfo {
	return &v1alpha1.ComponentInfo{
		RepositorySpec: &apiextensionsv1.JSON{Raw: []byte(`{"type":"OCIRepository/v1","baseUrl":"https://registry.example.com","subPath":"mirror"}`)},
		Component:      "acme.org/podinfo",
		Version:        "6.9.1",
	}
}

// trevex's example from the ADR 0035 review, verbatim, after the component was transferred to
// registry.example.com/mirror.
const trevexTemplate = `
image:
  repository: '${images["podinfo-image"].repositoryWithRegistry}'
  tag: '${images["podinfo-image"].tag}'
`

func TestRender(t *testing.T) {
	transferred := image("podinfo-image", "registry.example.com/mirror/stefanprodan/podinfo:6.9.1", nil)
	redis := image("redis", "registry.example.com/mirror/library/redis:7.4@"+redisDigest, nil)

	tests := []struct {
		name   string
		desc   *descriptor.Descriptor
		values map[string]any
		uses   map[string][]string
	}{
		{
			name: "trevex example",
			desc: desc(chart(t, trevexTemplate), transferred),
			values: map[string]any{"image": map[string]any{
				"repository": "registry.example.com/mirror/stefanprodan/podinfo",
				"tag":        "6.9.1",
			}},
			uses: map[string][]string{
				"image.repository": {"podinfo-image"},
				"image.tag":        {"podinfo-image"},
			},
		},
		{
			name: "composed values: global registry and one reference string from two images",
			desc: desc(chart(t, `
global:
  imageRegistry: '${images["podinfo-image"].registry}'
cache:
  image: '${images.redis.repositoryWithRegistry}:${images.redis.tag}@${images.redis.digest} (for ${images["podinfo-image"].repository})'
`), transferred, redis),
			values: map[string]any{
				"global": map[string]any{"imageRegistry": "registry.example.com"},
				"cache": map[string]any{
					"image": "registry.example.com/mirror/library/redis:7.4@" + redisDigest + " (for mirror/stefanprodan/podinfo)",
				},
			},
			uses: map[string][]string{
				"global.imageRegistry": {"podinfo-image"},
				"cache.image":          {"podinfo-image", "redis"},
			},
		},
		{
			name: "standalone expressions keep their type, plain values pass through",
			desc: desc(chart(t, `
replicaCount: 2
ui:
  message: hello
  color: '#34577c'
pinned: '${images.redis.digest != ""}'
imageCount: '${size(images)}'
all: '${images.redis}'
workers:
- name: w1
  image: '${images.redis.reference}'
"my.key": '${images.redis.tag}'
`), transferred, redis),
			values: map[string]any{
				"replicaCount": float64(2),
				"ui":           map[string]any{"message": "hello", "color": "#34577c"},
				"pinned":       true,
				"imageCount":   int64(2),
				"all": map[string]any{
					"host": "registry.example.com", "registry": "registry.example.com",
					"repository": "mirror/library/redis", "tag": "7.4", "digest": redisDigest,
					"reference": "7.4@" + redisDigest, "repositoryWithRegistry": "registry.example.com/mirror/library/redis",
					"imageReference": "registry.example.com/mirror/library/redis:7.4@" + redisDigest,
				},
				"workers": []any{map[string]any{"name": "w1", "image": "7.4@" + redisDigest}},
				"my.key":  "7.4",
			},
			uses: map[string][]string{
				"pinned":           {"redis"},
				"imageCount":       {AnyImage},
				"all":              {"redis"},
				"workers[0].image": {"redis"},
				`["my.key"]`:       {"redis"},
			},
		},
		{
			name: "localBlob image resolves against the component's repository",
			desc: func() *descriptor.Descriptor {
				blob := descriptor.Resource{Type: ImageResourceType, Access: &v2.LocalBlob{
					Type:           runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
					LocalReference: redisDigest,
					MediaType:      "application/vnd.oci.image.manifest.v1+json",
				}}
				blob.Name, blob.Version = "agent", "1.0.0"
				return desc(chart(t, `agent: '${images.agent.repositoryWithRegistry}@${images.agent.digest}'`), blob)
			}(),
			values: map[string]any{
				"agent": "registry.example.com/mirror/component-descriptors/acme.org/podinfo@" + redisDigest,
			},
			uses: map[string][]string{"agent": {"agent"}},
		},
		{
			name: "digest falls back to the descriptor digest",
			desc: func() *descriptor.Descriptor {
				img := transferred
				img.Digest = &descriptor.Digest{HashAlgorithm: "SHA-256", Value: podinfoDigest[len("sha256:"):]}
				return desc(chart(t, `digest: '${images["podinfo-image"].digest}'`), img)
			}(),
			values: map[string]any{"digest": podinfoDigest},
			uses:   map[string][]string{"digest": {"podinfo-image"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Render(t.Context(), tt.desc, chartID, component())
			require.NoError(t, err)
			assert.Equal(t, tt.values, res.Values)
			assert.Equal(t, tt.uses, res.Uses)
		})
	}
}

func TestRenderNoLabel(t *testing.T) {
	res, err := Render(t.Context(), desc(chart(t, "")), chartID, component())
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestRenderByIdentity(t *testing.T) {
	amd := image("agent", "registry.example.com/agent:1.0-amd64", runtime.Identity{"architecture": "amd64"})
	arm := image("agent", "registry.example.com/agent:1.0-arm64", runtime.Identity{"architecture": "arm64"})
	// No resolver handles this access. It must not matter, because no expression reads it.
	unresolvable := descriptor.Resource{Type: ImageResourceType, Access: &runtime.Raw{
		Type: runtime.NewVersionedType("s3", "v1"), Data: []byte(`{"type":"s3/v1","bucket":"b"}`),
	}}
	unresolvable.Name, unresolvable.Version = "unused", "1.0.0"

	d := desc(chart(t, `
amd: '${image("agent", {"architecture": "amd64"}).imageReference}'
arm:
  repository: '${image("agent", {"architecture": "arm64"}).repositoryWithRegistry}'
  tag: '${image("agent", {"architecture": "arm64", "version": "1.0.0"}).tag}'
`), amd, arm, unresolvable)

	res, err := Render(t.Context(), d, chartID, component())
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"amd": "registry.example.com/agent:1.0-amd64",
		"arm": map[string]any{"repository": "registry.example.com/agent", "tag": "1.0-arm64"},
	}, res.Values)
	assert.Equal(t, map[string][]string{
		"amd":            {"agent{architecture=amd64}"},
		"arm.repository": {"agent{architecture=arm64}"},
		"arm.tag":        {"agent{architecture=arm64,version=1.0.0}"},
	}, res.Uses)
	require.NoError(t, Validate(d, chartID))

	t.Run("without a selector the name is ambiguous", func(t *testing.T) {
		d := desc(chart(t, `x: '${image("agent").tag}'`), amd, arm)
		require.ErrorIs(t, Validate(d, chartID), ErrAmbiguousImage)
		_, err := Render(t.Context(), d, chartID, component())
		require.ErrorIs(t, err, ErrAmbiguousImage)
	})

	t.Run("a selector that matches nothing", func(t *testing.T) {
		d := desc(chart(t, `x: '${image("agent", {"architecture": "s390x"}).tag}'`), amd, arm)
		require.ErrorIs(t, Validate(d, chartID), ErrUnknownImage)
	})

	t.Run("dynamic selector is checked only at deploy time", func(t *testing.T) {
		d := desc(chart(t, `x: '${image("agent", {"architecture": ["s390x"][0]}).tag}'`), amd, arm)
		require.NoError(t, Validate(d, chartID))
		_, err := Render(t.Context(), d, chartID, component())
		require.Error(t, err)
		assert.Contains(t, err.Error(), `no image resource matches: "agent"{architecture=s390x}`)
	})
}

func TestRenderErrors(t *testing.T) {
	podinfo := image("podinfo-image", "registry.example.com/mirror/stefanprodan/podinfo:6.9.1", nil)
	amd := image("agent", "registry.example.com/agent:1.0-amd64", runtime.Identity{"architecture": "amd64"})
	arm := image("agent", "registry.example.com/agent:1.0-arm64", runtime.Identity{"architecture": "arm64"})
	mismatched := image("podinfo-image", "registry.example.com/mirror/stefanprodan/podinfo:6.9.1@"+redisDigest, nil)
	mismatched.Digest = &descriptor.Digest{HashAlgorithm: "SHA-256", Value: podinfoDigest[len("sha256:"):]}

	tests := []struct {
		name    string
		desc    *descriptor.Descriptor
		wantErr string
		is      error
	}{
		{
			name:    "unknown image name",
			desc:    desc(chart(t, `tag: '${images.podinfo.tag}'`), podinfo),
			wantErr: `tag: no image resource matches: "podinfo"`,
			is:      ErrUnknownImage,
		},
		{
			name:    "name shared by two resources that differ in extraIdentity",
			desc:    desc(chart(t, `agent: '${images.agent.tag}'`), podinfo, amd, arm),
			wantErr: `agent: several image resources match: "agent" matches {architecture=amd64,name=agent,version=1.0.0}, {architecture=arm64,name=agent,version=1.0.0}; pick one with image(name, {...})`,
			is:      ErrAmbiguousImage,
		},
		{
			name:    "expression does not compile",
			desc:    desc(chart(t, `tag: '${images["podinfo-image"].tag +}'`), podinfo),
			wantErr: "tag: ERROR: <input>:1:30: Syntax error: mismatched input '<EOF>'",
		},
		{
			name:    "mixed string with a non-string part",
			desc:    desc(chart(t, `count: 'images: ${size(images)}'`), podinfo),
			wantErr: "found no matching overload for '_+_' applied to '(string, int)'",
		},
		{
			name:    "unterminated expression",
			desc:    desc(chart(t, `tag: '${images.podinfo.tag'`), podinfo),
			wantErr: "tag: unterminated expression starting at offset 0",
		},
		{
			name:    "label not signed",
			desc:    desc(chart(t, trevexTemplate, func(l *descriptor.Label) { l.Signing = false }), podinfo),
			wantErr: "must set signing: true",
			is:      ErrInvalidLabel,
		},
		{
			name:    "unknown label version",
			desc:    desc(chart(t, trevexTemplate, func(l *descriptor.Label) { l.Version = "v2" }), podinfo),
			wantErr: `unsupported version "v2"`,
			is:      ErrInvalidLabel,
		},
		{
			name:    "access and descriptor digests disagree",
			desc:    desc(chart(t, trevexTemplate), mismatched),
			wantErr: "access digest " + redisDigest + " disagrees with descriptor digest " + podinfoDigest,
		},
		{
			name:    "cost limit",
			desc:    desc(chart(t, `big: '${lists.range(200000).map(x, x * x).size()}'`), podinfo),
			wantErr: "big: operation cancelled: actual cost limit exceeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Render(t.Context(), tt.desc, chartID, component())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.is != nil {
				assert.ErrorIs(t, err, tt.is)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	// An access no resolver handles: Render would fail on it, Validate never resolves it.
	unresolvable := descriptor.Resource{Type: ImageResourceType, Access: &runtime.Raw{
		Type: runtime.NewVersionedType("s3", "v1"), Data: []byte(`{"type":"s3/v1","bucket":"b"}`),
	}}
	unresolvable.Name, unresolvable.Version = "podinfo-image", "1.0.0"

	t.Run("valid template, image access never resolved", func(t *testing.T) {
		d := desc(chart(t, trevexTemplate), unresolvable)
		require.NoError(t, Validate(d, chartID))
		_, err := Render(t.Context(), d, chartID, component())
		require.Error(t, err, "Render resolves accesses, Validate does not")
	})

	t.Run("reports every bad path", func(t *testing.T) {
		d := desc(chart(t, `
image:
  repository: '${images.podinfo.repositoryWithRegistry}'
  tag: '${images["podinfo-image"].tag + 1}'
`), unresolvable)
		err := Validate(d, chartID)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrUnknownImage)
		assert.Contains(t, err.Error(), `image.repository: no image resource matches: "podinfo"`)
		assert.Contains(t, err.Error(), "image.tag: ERROR")
	})
}

func TestSplitExpressions(t *testing.T) {
	tests := []struct {
		in         string
		cel        string
		standalone bool
	}{
		{in: `${a.b}`, cel: `a.b`, standalone: true},
		{in: `${ {"k": "}"}.k }`, cel: `{"k": "}"}.k`, standalone: true},
		{in: `x-${a}-${b}`, cel: `"x-" + (a) + "-" + (b)`},
		{in: `${a}${b}`, cel: `(a) + (b)`},
		{in: `say "${a}"`, cel: `"say \"" + (a) + "\""`},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			segs, err := splitExpressions(tt.in)
			require.NoError(t, err)
			cel, standalone := toCEL(segs)
			assert.Equal(t, tt.cel, cel)
			assert.Equal(t, tt.standalone, standalone, "%+v", segs)
		})
	}
}
