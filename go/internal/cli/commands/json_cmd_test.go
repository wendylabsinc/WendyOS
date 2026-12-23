package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WDY-4630 B06: a wendy.json beside a Compose file leaves build contexts to
// Compose, and deployment accepts it; validation must not demand them.
func TestJSONValidateAcceptsComposeCompanion(t *testing.T) {
	const manifest = `{"appId":"sh.wendy.example","services":{"web":{"entitlements":[{"type":"network"}]}}}`
	const compose = "services:\n  web:\n    build: ./web\n"

	run := func(dir string, args ...string) error {
		t.Helper()
		cmd := newJSONValidateCmd()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		t.Chdir(dir)
		return cmd.Execute()
	}

	companion := t.TempDir()
	if err := os.WriteFile(filepath.Join(companion, "wendy.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(companion, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {companion}, {filepath.Join(companion, "wendy.json")}} {
		if err := run(companion, args...); err != nil {
			t.Fatalf("validate %v rejected a Compose companion: %v", args, err)
		}
	}

	// A companion is still checked for what Compose does not own.
	invalid := t.TempDir()
	if err := os.WriteFile(filepath.Join(invalid, "wendy.json"), []byte(`{"appId":"sh.wendy.example","services":{"web":{"entitlements":[{"type":"no-such"}]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(invalid, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(invalid); err == nil {
		t.Fatal("validate accepted a companion with an unknown entitlement type")
	}

	// Without a Compose file the manifest stands alone and needs its contexts.
	standalone := t.TempDir()
	if err := os.WriteFile(filepath.Join(standalone, "wendy.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(standalone); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("standalone manifest without contexts: err = %v, want context is required", err)
	}
}
