package buildlog

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBuildLogRetention(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", root)
	warn := func(err error) { t.Errorf("unexpected cleanup warning: %v", err) }
	old, err := Create(warn)
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(old, false, warn); err != nil {
		t.Fatal(err)
	}
	failed, err := Create(warn)
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(failed, false, warn); err != nil {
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

	successful, err := Create(warn)
	if err != nil {
		t.Fatal(err)
	}
	if err := Finish(successful, true, warn); err != nil {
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

func TestCreateContinuesAfterPruningFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", root)
	dir := filepath.Join(root, "logs", "wendy-lite")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-retention - time.Hour)
	prefix := expired.UTC().Format(dateLayout)
	blocked := filepath.Join(dir, prefix+"-a.log")
	prunable := filepath.Join(dir, prefix+"-b.log")
	for _, path := range []string{blocked, prunable} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, expired, expired); err != nil {
			t.Fatal(err)
		}
	}

	var warnings []error
	warn := func(err error) { warnings = append(warnings, err) }
	log, err := create(warn, func(path string) error {
		if path == blocked {
			return os.ErrPermission
		}
		return os.Remove(path)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.WriteString("new build\n"); err != nil {
		t.Error(err)
	}
	if err := Finish(log, true, warn); err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !errors.Is(warnings[0], os.ErrPermission) || !strings.Contains(warnings[0].Error(), strconv.Quote(blocked)) {
		t.Errorf("warnings = %v, want one permission warning for %q", warnings, blocked)
	}
	if _, err := os.Stat(blocked); err != nil {
		t.Errorf("expected the blocked log to remain: %v", err)
	}
	if _, err := os.Stat(prunable); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected the next expired log to be removed, got %v", err)
	}
}
