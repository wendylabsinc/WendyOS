package camera_test

import (
	"os/exec"
	"strings"
	"testing"
)

// Check the production graph, including transitive imports through shared
// helpers. A caller with a connection should not pull in the CLI or an app.
func TestCameraLibraryDependencies(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", ".", "../thermal")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("listing dependencies: %v\n%s", err, output)
	}
	const module = "github.com/wendylabsinc/wendy/"
	for dep := range strings.Lines(string(output)) {
		path, ok := strings.CutPrefix(strings.TrimSpace(dep), module)
		if !ok {
			continue
		}
		for _, prefix := range []string{"go/internal/cli", "go/cmd", "go/macos", "go/android", "apps", "sdk"} {
			if path == prefix || strings.HasPrefix(path, prefix+"/") {
				t.Errorf("camera or thermal depends on %s", path)
			}
		}
	}
}
