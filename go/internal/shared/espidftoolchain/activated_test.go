//go:build darwin || linux

package espidftoolchain

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestActiveEnvironment(t *testing.T) {
	root := t.TempDir()
	t.Setenv("IDF_PATH", filepath.Join(root, "esp idf"))
	t.Setenv("IDF_PYTHON_ENV_PATH", "")
	if ActiveEnvironment() != nil {
		t.Fatal("incomplete activation")
	}
	t.Setenv("IDF_PYTHON_ENV_PATH", filepath.Join(root, "python env"))
	active := ActiveEnvironment()
	if active == nil {
		t.Fatal("missing activation")
	}
	if err := os.MkdirAll(filepath.Dir(active.Python), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(active.Python, []byte("#!/bin/sh\necho 'ESP-IDF v6.0.3'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := active.Check(t.Context(), EIMToolchain{Version: "v6.0.3"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := active.Check(t.Context(), EIMToolchain{Version: "v6.1"}, io.Discard); err == nil {
		t.Fatal("accepted wrong IDF release")
	}
	cmd := active.CommandContext(t.Context(), "idf.py", "build", "one argument")
	if want := []string{active.Python, filepath.Join(root, "esp idf", "tools", "idf.py"), "build", "one argument"}; !slices.Equal(cmd.Args, want) {
		t.Fatalf("args %q, want %q", cmd.Args, want)
	}
}
