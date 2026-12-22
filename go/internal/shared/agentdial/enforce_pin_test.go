package agentdial

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

// TestNoPromptInIdentityPath fails if whichever non-test file in this package
// declares the identity refusals also reaches for an interactive confirmation,
// and fails just as loudly if no file declares them at all — an assertion that
// has quietly stopped scanning anything is worse than no assertion.
func TestNoPromptInIdentityPath(t *testing.T) {
	t.Helper()

	// The declarations that mark a file as part of the identity path. Both
	// refusals live behind these two.
	decls := []string{"func EnforcePinAt(", "func EnforceIdentityAt(", "func ApplyDeviceIdentity(", "func challengeUnprovisionedDevice("}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading package directory: %v", err)
	}
	found := make(map[string]string, len(decls))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, readErr := os.ReadFile(name)
		if readErr != nil {
			t.Fatalf("reading %s: %v", name, readErr)
		}
		text := string(src)
		var declared []string
		for _, decl := range decls {
			if strings.Contains(text, decl) {
				declared = append(declared, decl)
				found[decl] = name
			}
		}
		if len(declared) == 0 {
			continue
		}
		if strings.Contains(text, "tui.Confirm") {
			t.Errorf("%s declares %v and calls a tui.Confirm* prompt: the identity path must refuse, never ask — a MITM warning that can be dismissed gets dismissed", name, declared)
		}
	}
	for _, decl := range decls {
		if found[decl] == "" {
			t.Errorf("no non-test file in this package declares %q, so this check is scanning nothing; point it at wherever the identity refusals now live", decl)
		}
	}
}

// TestDecideFallbackAction unit-tests EnforceIdentityAt's read-only
// fallback decision directly, rather than through a real lock-timeout wait.
//
// Driving the ErrTimeout branch end-to-end would mean either holding
// config.lock for the real 10s updateLockTimeout (config's own var, unexported
// and in a different package — not something this package can shorten without
// adding test-only exported API to config, which the review ruling for this
// fix explicitly rejected) or introducing a seam that does not otherwise exist
// in this package. decideFallbackAction is the whole of that decision, pulled
// out into a pure function precisely so it can be tested without either. The
// shape of a real timeout error — that it satisfies errors.Is(err,
// flock.ErrTimeout) — is covered end-to-end by config's own
// TestUpdateGivesUpWhileAnotherProcessHoldsTheLock (extended by this same fix
// to assert exactly that). Together the two tests cover what one slow,
// flaky end-to-end test would have: config produces a properly-wrapped
// timeout error, and this package's fallback reacts to that wrapping
// correctly.
func TestDecideFallbackAction(t *testing.T) {
	refused := ErrDeviceIdentityRefused
	timeout := fmt.Errorf("%w: another wendy process has held config.lock for over 10s; retry once it finishes", flock.ErrTimeout)
	otherErr := errors.New("locking /home/x/.wendy/config.lock: permission denied")

	tests := []struct {
		name      string
		updateErr error
		changed   bool
		refusal   error
		want      fallbackAction
	}{
		{"timeout with a pin to record warns instead of writing", timeout, true, nil, fallbackWarnUnrecorded},
		{"other lock error with a pin to record saves unlocked", otherErr, true, nil, fallbackSaveUnlocked},
		{"nothing changed: no warning, no save, even on timeout", timeout, false, nil, fallbackNothing},
		{"nothing changed: no warning, no save, even on another error", otherErr, false, nil, fallbackNothing},
		{"a refusal on timeout is returned as-is, never recorded", timeout, true, refused, fallbackNothing},
		{"a refusal on another lock error is returned as-is, never recorded", otherErr, true, refused, fallbackNothing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decideFallbackAction(tt.updateErr, tt.changed, tt.refusal); got != tt.want {
				t.Errorf("decideFallbackAction(%v, %v, %v) = %v, want %v", tt.updateErr, tt.changed, tt.refusal, got, tt.want)
			}
		})
	}
}
