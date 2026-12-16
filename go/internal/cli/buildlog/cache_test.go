package buildlog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildLogRetention(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", root)
	old, err := Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(old, false); err != nil {
		t.Fatal(err)
	}
	failed, err := Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(failed, false); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	recent := now.Add(-4 * 24 * time.Hour)
	if err := os.Chtimes(failed.Name(), recent, recent); err != nil {
		t.Fatal(err)
	}

	expired := now.Add(-6 * 24 * time.Hour)
	if err := os.Chtimes(old.Name(), expired, expired); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(filepath.Dir(old.Name()), "unrelated.log")
	if err := os.WriteFile(unrelated, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(unrelated, expired, expired); err != nil {
		t.Fatal(err)
	}

	successful, err := Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(successful, true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{old.Name(), successful.Name()} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected %s to be removed, got %v", path, err)
		}
	}
	for _, path := range []string{failed.Name(), unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to be kept: %v", path, err)
		}
	}
}
