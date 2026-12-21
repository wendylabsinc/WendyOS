package lteverify

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	digest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const lteDef = `{"appId":"wendy-lte-service","entitlements":[{"type":"lte-modem"}]}`

func mustT[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func layer(t *testing.T, content string) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "bin", Size: int64(len(content)), Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte(content))
	tw.Close()
	return static.NewLayer(buf.Bytes(), types.OCIUncompressedLayer)
}

// baseImage is a built arm64 image before the CLI labels it.
func baseImage(t *testing.T, layers ...string) v1.Image {
	t.Helper()
	img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
	for _, l := range layers {
		img = mustT[v1.Image](t)(mutate.AppendLayers(img, layer(t, l)))
	}
	cf := mustT[*v1.ConfigFile](t)(img.ConfigFile())
	cf.OS, cf.Architecture = "linux", "arm64"
	cf.Config.Entrypoint = []string{"/bin"}
	return mustT[v1.Image](t)(mutate.ConfigFile(img, cf))
}

// withAppDefinition is the CLI's finalization (cli/commands withAppDefinition).
func withAppDefinition(t *testing.T, img v1.Image, def string) v1.Image {
	t.Helper()
	cfg := mustT[*v1.ConfigFile](t)(img.ConfigFile()).Config
	cfg.Labels = maps.Clone(cfg.Labels)
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	cfg.Labels[appConfigLabel] = def
	return mustT[v1.Image](t)(mutate.Config(img, cfg))
}

// withProof signs img's manifest as f would and carries the proof.
func withProof(t *testing.T, f *fixture, img v1.Image, o opts) v1.Image {
	t.Helper()
	signed := mustT[[]byte](t)(img.RawManifest())
	return carry(img, signed, f.sign(t, signed, o))
}

func carry(img v1.Image, signed, bundle []byte) v1.Image {
	return mutate.Annotations(img, map[string]string{
		SignedManifestAnnotation: base64.StdEncoding.EncodeToString(signed),
		BundleAnnotation:         base64.StdEncoding.EncodeToString(bundle),
	}).(v1.Image)
}

// held is img as the runtime would hold it.
func held(t *testing.T, img v1.Image) Image {
	t.Helper()
	raw := mustT[[]byte](t)(img.RawManifest())
	m := mustT[*v1.Manifest](t)(img.Manifest())
	out := Image{Digest: "sha256:" + hexSHA256(raw), Manifest: raw, Config: mustT[[]byte](t)(img.RawConfigFile())}
	for _, l := range m.Layers {
		out.Layers = append(out.Layers, ocispec.Descriptor{MediaType: string(l.MediaType), Digest: digest.Digest(l.Digest.String()), Size: l.Size, Annotations: l.Annotations})
	}
	return out
}

// rawImage is a held image whose manifest bytes were edited after signing.
func rawImage(t *testing.T, base Image, edit func(string) string) Image {
	t.Helper()
	out := base
	out.Manifest = []byte(edit(string(base.Manifest)))
	out.Digest = "sha256:" + hexSHA256(out.Manifest)
	return out
}

func TestVerifyImage(t *testing.T) {
	f, other := newFixture(t), newFixture(t)
	base := baseImage(t, "lte service v1", "lte data")
	final := withAppDefinition(t, base, lteDef)
	img := withProof(t, f, final, good())
	ok := held(t, img)

	if err := VerifyImage(f.rootJSON, ok, AppID, ""); err != nil {
		t.Fatalf("signed image refused: %v", err)
	}
	// The CLI finalizes again at publish: the same definition leaves the
	// carrying manifest byte for byte, so it still verifies.
	again := held(t, withAppDefinition(t, img, lteDef))
	if !bytes.Equal(again.Manifest, ok.Manifest) {
		t.Fatal("re-finalizing with the same definition changed the manifest")
	}
	if err := VerifyImage(f.rootJSON, again, AppID, ""); err != nil {
		t.Fatalf("re-finalized image refused: %v", err)
	}

	signedOf := func(img v1.Image) []byte { return mustT[[]byte](t)(img.RawManifest()) }
	bundleOf := func(i v1.Image) []byte {
		return f.sign(t, signedOf(i), good())
	}
	reuseProof := func(i v1.Image) Image { // i's content under img's proof
		return held(t, carry(i, signedOf(final), bundleOf(final)))
	}
	signedFor := func(def string) Image { // properly signed, other definition
		return held(t, withProof(t, f, withAppDefinition(t, base, def), good()))
	}
	swapLayer := ok
	swapLayer.Layers = append([]ocispec.Descriptor(nil), ok.Layers...)
	swapLayer.Layers[1].Digest = held(t, baseImage(t, "lte service v1", "other data")).Layers[1].Digest
	swapConfig := ok
	swapConfig.Config = mustT[[]byte](t)(withAppDefinition(t, base, lteDef+" ").RawConfigFile())
	wrongDigest := ok
	wrongDigest.Digest = "sha512:" + strings.Repeat("0", 128)
	docker := mutate.MediaType(final, types.DockerManifestSchema2)
	b64 := base64.StdEncoding.EncodeToString
	bundle := bundleOf(final)

	for name, c := range map[string]struct {
		img          Image
		app, service string
		root         []byte
	}{
		// identity conventions, checked first
		"other app ID":             {ok, "other-app", "", f.rootJSON},
		"sibling named as the app": {ok, AppID, AppID, f.rootJSON},
		"named sibling":            {ok, AppID, "lte", f.rootJSON},
		// signer and trust
		"other signer URI":      {held(t, withProof(t, f, final, opts{uri: "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/signer/wendy-lte-service-ec", issuer: Issuer, digestAlg: good().digestAlg})), AppID, "", f.rootJSON},
		"untrusted root":        {ok, AppID, "", other.rootJSON},
		"proof over base image": {held(t, carry(final, signedOf(base), f.sign(t, signedOf(base), good()))), AppID, "", f.rootJSON},
		// substitutions under a reused proof
		"layer substitution":     {reuseProof(withAppDefinition(t, baseImage(t, "lte service v1", "other data"), lteDef)), AppID, "", f.rootJSON},
		"layer appended":         {reuseProof(withAppDefinition(t, baseImage(t, "lte service v1", "lte data", "extra"), lteDef)), AppID, "", f.rootJSON},
		"app definition changed": {reuseProof(withAppDefinition(t, base, lteDef+" ")), AppID, "", f.rootJSON},
		"unsigned annotation":    {reuseProof(mutate.Annotations(final, map[string]string{"org.opencontainers.image.title": "x"}).(v1.Image)), AppID, "", f.rootJSON},
		"held layer swapped":     {swapLayer, AppID, "", f.rootJSON},
		"held layer missing":     {Image{Digest: ok.Digest, Manifest: ok.Manifest, Config: ok.Config, Layers: ok.Layers[:1]}, AppID, "", f.rootJSON},
		"held config swapped":    {swapConfig, AppID, "", f.rootJSON},
		"pinned digest other":    {Image{Digest: again.Digest[:7] + strings.Repeat("0", 64), Manifest: ok.Manifest, Config: ok.Config, Layers: ok.Layers}, AppID, "", f.rootJSON},
		"pinned digest sha512":   {wrongDigest, AppID, "", f.rootJSON},
		// app definition, properly signed
		"signed other app":       {signedFor(`{"appId":"other-app","entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed no entitlement":  {signedFor(`{"appId":"wendy-lte-service"}`), AppID, "", f.rootJSON},
		"signed service name":    {signedFor(`{"appId":"wendy-lte-service","serviceName":"lte","entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed services":        {signedFor(`{"appId":"wendy-lte-service","services":{"a":{}},"entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed duplicate appId": {signedFor(`{"appId":"other-app","appId":"wendy-lte-service","entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed case-folded key": {signedFor(`{"appId":"wendy-lte-service","APPID":"other-app","entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed unknown field":   {signedFor(`{"appId":"wendy-lte-service","bogus":1,"entitlements":[{"type":"lte-modem"}]}`), AppID, "", f.rootJSON},
		"signed no label":        {held(t, withProof(t, f, base, good())), AppID, "", f.rootJSON},
		"signed Docker manifest": {held(t, withProof(t, f, docker, good())), AppID, "", f.rootJSON},
		// proof encoding
		"no proof":             {held(t, final), AppID, "", f.rootJSON},
		"no bundle":            {held(t, mutate.Annotations(final, map[string]string{SignedManifestAnnotation: b64(signedOf(final))}).(v1.Image)), AppID, "", f.rootJSON},
		"base64 with newline":  {held(t, mutate.Annotations(final, map[string]string{SignedManifestAnnotation: b64(signedOf(final))[:8] + "\n" + b64(signedOf(final))[8:], BundleAnnotation: b64(bundle)}).(v1.Image)), AppID, "", f.rootJSON},
		"oversized bundle":     {held(t, carry(final, signedOf(final), append(bytes.Clone(bundle), bytes.Repeat([]byte(" "), maxBundle)...))), AppID, "", f.rootJSON},
		"duplicate bundle key": {held(t, carry(final, signedOf(final), []byte(`{"mediaType":"x",`+string(bundle[1:])))), AppID, "", f.rootJSON},
		// raw manifest edits after signing
		"duplicate config key": {rawImage(t, ok, func(s string) string {
			return strings.Replace(s, `"config":`, `"config":{"mediaType":"x","digest":"sha256:00","size":1},"config":`, 1)
		}), AppID, "", f.rootJSON},
		"case-folded layers key": {rawImage(t, ok, func(s string) string { return strings.Replace(s, `"layers":`, `"Layers":[],"layers":`, 1) }), AppID, "", f.rootJSON},
		"trailing value":         {rawImage(t, ok, func(s string) string { return s + "{}" }), AppID, "", f.rootJSON},
		"unknown field": {rawImage(t, ok, func(s string) string {
			return strings.Replace(s, `"config":`, `"subject":{"mediaType":"x","digest":"sha256:00","size":1},"config":`, 1)
		}), AppID, "", f.rootJSON},
	} {
		if err := VerifyImage(c.root, c.img, c.app, c.service); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}

// TestVerifyImageCloudLaunch passes what containerd gateLTE passes for a
// Cloud release launch: the app ID and raw service name of the app
// definition the release carries, and the digest the container is created
// from.
func TestVerifyImageCloudLaunch(t *testing.T) {
	f := newFixture(t)
	img := held(t, withProof(t, f, withAppDefinition(t, baseImage(t, "lte service v1"), lteDef), good()))
	var cfg struct {
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(img.Config, &cfg); err != nil {
		t.Fatal(err)
	}
	var appCfg appconfig.AppConfig
	if err := json.Unmarshal([]byte(cfg.Config.Labels[appConfigLabel]), &appCfg); err != nil {
		t.Fatal(err)
	}
	if appCfg.ServiceName != "" {
		t.Fatalf("a Cloud release names service %q", appCfg.ServiceName)
	}
	if err := VerifyImage(f.rootJSON, img, appCfg.AppID, appCfg.ServiceName); err != nil {
		t.Fatalf("Cloud launch refused: %v", err)
	}
	for _, c := range []struct{ app, service string }{
		{AppID, AppID},         // a sibling service named like the app
		{AppID, "lte-service"}, // any named service
		{"", ""},               // no app ID
		{"wendy-lte-service2", ""},
		{"Wendy-LTE-Service", ""},
	} {
		if err := VerifyImage(f.rootJSON, img, c.app, c.service); err == nil {
			t.Errorf("app %q service %q: accepted", c.app, c.service)
		}
	}
}
