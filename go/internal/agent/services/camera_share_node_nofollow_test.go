package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A share node's path is in the host's /dev, which a camera app made by an
// earlier agent can still write to. The agent opens that path as root, so it
// must open the node itself and never what a planted symlink points at.
func TestOpenShareNodeV4L2RefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "video9")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	_, err := openShareNodeV4L2(nil, link, testSharedMode)
	if !errors.Is(err, unix.ELOOP) {
		t.Fatalf("opening a symlinked share node: %v; want it refused with ELOOP", err)
	}
}
