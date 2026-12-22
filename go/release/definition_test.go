package release_test

import (
	"errors"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/wendylabsinc/wendy/go/release"
)

func TestDefinitionLabel(t *testing.T) {
	raw := []byte(`{"appId":"sh.wendy.viewer","version":"1.0"}`)
	_, _, err := release.Definition(raw, "other")
	var mismatch *release.AppMismatch
	if !errors.As(err, &mismatch) || mismatch.Actual != "sh.wendy.viewer" {
		t.Fatal(err)
	}
	cfg, def, err := release.Definition(raw, "sh.wendy.viewer")
	if err != nil || cfg.AppID != "sh.wendy.viewer" {
		t.Fatal(err)
	}
	img, err := release.WithDefinition(empty.Image, def)
	if err != nil {
		t.Fatal(err)
	}
	labels, err := img.ConfigFile()
	if err != nil || labels.Config.Labels[release.AppConfigLabel] != string(def) {
		t.Fatalf("label mismatch: %v", err)
	}
	base, err := empty.Image.ConfigFile()
	if err != nil || base.Config.Labels[release.AppConfigLabel] != "" {
		t.Fatal("input mutated")
	}
}
