package lteverify

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// The proof travels in the child image manifest as two annotations, each the
// standard base64 of exact bytes:
//
//   - SignedManifestAnnotation: the finalized unsigned manifest, as the CLI
//     produces it after labelling the config with the app definition.
//   - BundleAnnotation: a Sigstore bundle (Verify) over those manifest bytes.
//
// The carrying manifest is the signed one plus these two annotations, and
// nothing else may differ.
const (
	SignedManifestAnnotation = "sh.wendy.lte/signed-manifest"
	BundleAnnotation         = "sh.wendy.lte/sigstore-bundle"
)

// AppID is the only app this proof admits. It runs as a single-service app:
// no service name, so its container is named by the app ID alone
// (containerd.ContainerName).
const AppID = "wendy-lte-service"

// appConfigLabel is the config label the CLI writes the app definition to
// (agent services.AppConfigLabel).
const appConfigLabel = "sh.wendy/app-config"

// Bounds on what is read before anything is verified.
const (
	maxManifest       = 256 << 10
	maxSignedManifest = 64 << 10
	maxBundle         = 64 << 10
	maxConfig         = 1 << 20
	maxAppDefinition  = 64 << 10
)

// Image is the release image exactly as the runtime holds and launches it.
type Image struct {
	Digest   string               // the pinned manifest digest the container is created from
	Manifest []byte               // the stored manifest bytes under Digest
	Config   []byte               // the stored config blob
	Layers   []ocispec.Descriptor // the ordered layers the runtime unpacks
}

// manifest is the subset of an OCI image manifest a proof may carry. Any
// other field is refused.
type manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType"`
	Config        descriptor        `json:"config"`
	Layers        []descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

type descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

var layerMediaTypes = map[string]bool{
	ocispec.MediaTypeImageLayer:     true,
	ocispec.MediaTypeImageLayerGzip: true,
	ocispec.MediaTypeImageLayerZstd: true,
}

// VerifyImage verifies img as the LTE service release for appID launched with
// serviceName, the raw service name of the launch (appconfig ServiceName),
// against trustedRootJSON (supplied by the agent, never the image).
// It returns nil only when the manifest stored under img.Digest is the signed
// manifest plus the proof annotations, the config and layers are the signed
// ones, and the app definition in the config is the single-service
// wendy-lte-service app with the lte-modem entitlement.
func VerifyImage(trustedRootJSON []byte, img Image, appID, serviceName string) error {
	if appID != AppID || serviceName != "" {
		return fmt.Errorf("lteverify: app %q service %q is not the single-service %s app", appID, serviceName, AppID)
	}
	if len(img.Manifest) > maxManifest {
		return fmt.Errorf("lteverify: manifest is %d bytes, over %d", len(img.Manifest), maxManifest)
	}
	if want := "sha256:" + hexSHA256(img.Manifest); img.Digest != want {
		return fmt.Errorf("lteverify: manifest digest is %s, not the pinned %q", want, img.Digest)
	}
	var carried manifest
	if err := strictDecode(img.Manifest, &carried); err != nil {
		return fmt.Errorf("lteverify: manifest: %w", err)
	}
	signed, err := annotationBytes(carried.Annotations, SignedManifestAnnotation, maxSignedManifest)
	if err != nil {
		return err
	}
	bundle, err := annotationBytes(carried.Annotations, BundleAnnotation, maxBundle)
	if err != nil {
		return err
	}
	if err := strictDecode(bundle, new(json.RawMessage)); err != nil {
		return fmt.Errorf("lteverify: bundle: %w", err)
	}
	if err := Verify(trustedRootJSON, signed, bundle); err != nil {
		return err
	}

	var m manifest
	if err := strictDecode(signed, &m); err != nil {
		return fmt.Errorf("lteverify: signed manifest: %w", err)
	}
	if err := sameExceptProof(img.Manifest, signed); err != nil {
		return err
	}
	if m.SchemaVersion != 2 || m.MediaType != ocispec.MediaTypeImageManifest || m.Config.MediaType != ocispec.MediaTypeImageConfig {
		return fmt.Errorf("lteverify: signed manifest is not an OCI image manifest with an OCI config")
	}
	if len(m.Layers) == 0 || len(img.Layers) != len(m.Layers) {
		return fmt.Errorf("lteverify: %d layers to run, signed manifest has %d", len(img.Layers), len(m.Layers))
	}
	for i, l := range m.Layers {
		a := img.Layers[i]
		if !layerMediaTypes[l.MediaType] {
			return fmt.Errorf("lteverify: layer %d media type %q is not supported", i, l.MediaType)
		}
		if a.MediaType != l.MediaType || string(a.Digest) != l.Digest || a.Size != l.Size || !sameMap(a.Annotations, l.Annotations) ||
			len(a.URLs) > 0 || a.Data != nil || a.Platform != nil || a.ArtifactType != "" {
			return fmt.Errorf("lteverify: layer %d is not the signed layer %s", i, l.Digest)
		}
	}
	if len(img.Config) > maxConfig || int64(len(img.Config)) != m.Config.Size || "sha256:"+hexSHA256(img.Config) != m.Config.Digest {
		return fmt.Errorf("lteverify: config is not the signed config %s", m.Config.Digest)
	}
	return checkAppConfig(img.Config, appID)
}

// checkAppConfig holds the config's app definition to the LTE service: this
// app ID, one service, exactly one lte-modem entitlement.
func checkAppConfig(config []byte, appID string) error {
	var c struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := strictJSON(config); err != nil {
		return fmt.Errorf("lteverify: config: %w", err)
	}
	if err := json.Unmarshal(config, &c); err != nil {
		return fmt.Errorf("lteverify: config: %w", err)
	}
	def, ok := c.Config.Labels[appConfigLabel]
	if !ok || len(def) > maxAppDefinition {
		return fmt.Errorf("lteverify: config has no %s label of at most %d bytes", appConfigLabel, maxAppDefinition)
	}
	var cfg appconfig.AppConfig
	if err := strictDecode([]byte(def), &cfg); err != nil {
		return fmt.Errorf("lteverify: app definition: %w", err)
	}
	if w := appconfig.ValidateJSON([]byte(def)); len(w) > 0 {
		return fmt.Errorf("lteverify: app definition: %s", w[0])
	}
	if cfg.AppID != appID || len(cfg.Services) > 0 || cfg.ServiceName != "" {
		return fmt.Errorf("lteverify: app definition is app %q service %q with %d services, not the single-service %s", cfg.AppID, cfg.ServiceName, len(cfg.Services), appID)
	}
	n := 0
	for _, e := range cfg.Entitlements {
		if e.Type == appconfig.EntitlementLTEModem {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("lteverify: app definition has %d %s entitlements, want 1", n, appconfig.EntitlementLTEModem)
	}
	return nil
}

// annotationBytes decodes annotation key as canonical standard base64 of at
// most limit bytes.
func annotationBytes(annotations map[string]string, key string, limit int) ([]byte, error) {
	s, ok := annotations[key]
	if !ok || s == "" {
		return nil, fmt.Errorf("lteverify: manifest has no %s", key)
	}
	if base64.StdEncoding.DecodedLen(len(s)) > limit+2 {
		return nil, fmt.Errorf("lteverify: %s is over %d bytes", key, limit)
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(b) != s || len(b) > limit {
		return nil, fmt.Errorf("lteverify: %s is not canonical base64 of at most %d bytes", key, limit)
	}
	return b, nil
}

// sameExceptProof requires carried to be signed plus the two proof
// annotations, compared as JSON values.
func sameExceptProof(carried, signed []byte) error {
	var c, s map[string]any
	if err := decodeNumbers(carried, &c); err != nil {
		return err
	}
	if err := decodeNumbers(signed, &s); err != nil {
		return err
	}
	if a, ok := c["annotations"].(map[string]any); ok {
		delete(a, SignedManifestAnnotation)
		delete(a, BundleAnnotation)
		if len(a) == 0 {
			delete(c, "annotations")
		}
	}
	if a, ok := s["annotations"].(map[string]any); ok && len(a) == 0 {
		delete(s, "annotations")
	}
	if !reflect.DeepEqual(c, s) {
		return errors.New("lteverify: manifest differs from the signed manifest beyond the proof annotations")
	}
	return nil
}

func decodeNumbers(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

// strictDecode decodes the single JSON value in b into v, refusing unknown
// fields and the keys strictJSON refuses.
func strictDecode(b []byte, v any) error {
	if err := strictJSON(b); err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// strictJSON requires b to be exactly one JSON value in which no object has
// two keys that encoding/json could match to the same field: equal under
// case folding, as encoding/json matches struct fields.
func strictJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := walk(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

func walk(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			key := strings.ToLower(strings.ToUpper(k.(string)))
			if seen[key] {
				return fmt.Errorf("duplicate key %q", k)
			}
			seen[key] = true
			if err := walk(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := walk(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func sameMap(a, b map[string]string) bool {
	return len(a) == len(b) && (len(a) == 0 || reflect.DeepEqual(a, b))
}

func hexSHA256(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
