package mcudeploy

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/arduinotoolchain"
)

func TestCompileMCUSketch_ErrorsNameTheProjectFiles(t *testing.T) {
	sketch := &sketch{sourceDir: "/proj/sketch", buildDir: "/cache/arduino/sketches/ab/sketch", profile: "default"}
	opts := Options{Compile: func(context.Context, string, string, io.Writer) (*arduinotoolchain.Artifacts, error) {
		return nil, errors.New("the sketch does not compile:\n  /cache/arduino/sketches/ab/sketch/sketch.ino:3:1: error: expected ';'")
	}}
	_, err := compile(t.Context(), &appconfig.AppConfig{MCU: &appconfig.MCUConfig{Sketch: "sketch"}}, sketch, opts)
	if err == nil || !strings.Contains(err.Error(), "/proj/sketch/sketch.ino:3:1: error") || strings.Contains(err.Error(), "/cache/") {
		t.Fatalf("err = %v, want the project's path", err)
	}
}

func TestHeadlessWithoutSketchNeedsNoConnection(t *testing.T) {
	cfg := &appconfig.AppConfig{}
	plan, err := Preflight(t.Context(), nil, "", cfg, Options{})
	if err != nil || plan != nil {
		t.Fatalf("plan: %v %v", plan, err)
	}
	if err := Deploy(t.Context(), nil, plan, cfg, Options{}); err != nil {
		t.Fatal(err)
	}
}
