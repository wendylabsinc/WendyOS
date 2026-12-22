package oci

import (
	"os"
	"path/filepath"
	"testing"
)

// A swap would show the app its own files as root's and lock it out of them.
func TestRemapRootVolumesKeepsAccessToOwnFiles(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("creating files of several users needs root")
	}
	for _, tc := range []struct {
		name  string
		owner int
		want  bool
	}{
		{"only root's files", 0, true},
		{"another user's files", 999, true},
		{"the app's files", 1000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sub := filepath.Join(root, "data", "sub")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(sub, tc.owner, tc.owner); err != nil {
				t.Fatal(err)
			}
			spec := volumeSpec(t, root, "data", User{UID: 1000, GID: 1000})
			if err := RemapRootVolumes(spec, supportsRemap); err != nil {
				t.Fatal(err)
			}
			if got := spec.Mounts[len(spec.Mounts)-1].UIDMappings != nil; got != tc.want {
				t.Errorf("remapped = %v, want %v", got, tc.want)
			}
		})
	}
}
