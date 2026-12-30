//go:build !windows

package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwiftContainerRunFinalDiagnostic(t *testing.T) {
	dir := t.TempDir()
	// swiftly run +<version> swift <command> ...
	const script = `#!/bin/sh
case "$*" in
    *"package plugin --list") echo build-container-image ;;
    *"sdk list") echo "$2-wendyos-aarch64" ;;
    *"build-container-image "*) printf 'building\nfinal diagnostic'; exit "$BUILD_EXIT" ;;
    *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "swiftly"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name     string
		detached bool
		exit     string
	}{
		{"success", false, "0"},
		{"failure", false, "1"},
		{"detached failure", true, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BUILD_EXIT", tc.exit)
			ctx := context.WithValue(context.Background(), detachedJSONRunKey{}, tc.detached)
			var err error
			stdout, stderr := captureBoth(t, func() {
				err = buildSwiftContainerForRun(ctx, dir, "App", "localhost:5000", "arm64", false, false)
			})
			if (err != nil) != (tc.exit != "0") {
				t.Fatalf("build exit %s returned %v", tc.exit, err)
			}
			got, other := stdout, stderr
			if tc.detached {
				got, other = stderr, stdout
			}
			if other != "" || strings.Count(got, "final diagnostic") != 1 {
				t.Errorf("expected exactly one final diagnostic on the progress stream, got stdout %q stderr %q", stdout, stderr)
			}
		})
	}
}
