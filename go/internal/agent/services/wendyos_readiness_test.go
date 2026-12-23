package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Matches CheckReadiness for tegra234 in wendyos-update commit
// 1f160d407833783755af153a64f1b386e8f922ac, internal/connector/tegrauefi.
// See that revision's docs/cli-contract.md for the read-only check JSON contract.
// The updater owns boot-chain selection; the Agent must not infer it from SoC
// names, versions, or human-readable detail strings.
const readyRootfsJSON = `{"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":true,"detail":"not applicable: boot-chain A/B moves the rootfs slot"},{"name":"ESP capsule headroom","ok":true}]}`

func TestWendyOSInstallAcceptsUpdaterReadyVolatileOrin(t *testing.T) {
	trace := stubWendyOSPreflightBinary(t, `
case "$1" in
 check) [ "$#" = 2 ] && [ "$2" = --json ] || exit 9
 printf '%s\n' '`+readyRootfsJSON+`';;
 install) [ "$#" = 2 ] && [ "$2" = https://example.invalid/update.wendy ] || exit 9;;
 *) exit 9;;
esac
`)
	f := newJetsonPreparationFixture(t)
	f.seed(t, rootfsRedundancy, 6, 0)
	f.seed(t, rootfsRetryMax, 6, 3)
	// Demonstrate the exact incompatible legacy decision on the same state.
	if _, err := f.p.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "firmware-managed") {
		t.Fatalf("legacy volatile Orin reproduction: %v", err)
	}
	w := newWendyOSUpdater(zap.NewNop())
	w.prepareRootfs = func(ctx context.Context) error {
		_, err := f.p.prepare(ctx)
		if err != nil {
			return fmt.Errorf("cannot prepare Jetson rootfs A/B redundancy: %w", err)
		}
		return nil
	}
	if err := w.install(context.Background(), "https://example.invalid/update.wendy", nil, func(string, int32) {}); err != nil {
		t.Fatalf("updater-ready Orin must reach install without legacy EFI repair: %v", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("unexpected firmware writes: %v", f.writes)
	}
	f.wantVariable(t, rootfsRedundancy, 6, 0)
	f.wantVariable(t, rootfsRetryMax, 6, 3)
	assertWendyOSPreflightCalls(t, trace, "check\ninstall\n")
}

func TestWendyOSReadinessFallbackPreservesLegacyPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		exit           int
		reason         string // why the updater verdict did not delegate
	}{
		{"unsupported old engine", "", 1, `exit status 1`},
		{"not ready", `{"ok":false,"checks":[{"name":"rootfs A/B redundancy","ok":false}]}`, 5, `failed checks: "rootfs A/B redundancy"`},
		{"pending deployment", `{"ok":false,"checks":[{"name":"rootfs A/B redundancy","ok":true},{"name":"no pending update","ok":false}]}`, 5, `failed checks: "no pending update"`},
		{"other check failed", `{"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":true},{"name":"ESP capsule headroom","ok":false}]}`, 0, `failed checks: "ESP capsule headroom"`},
		{"failed exit with ready output", readyRootfsJSON, 1, `exit status 1`},
		{"malformed", "not json", 0, `malformed`},
		{"empty verdict", `{}`, 0, `malformed`},
		{"missing rootfs", `{"ok":true,"checks":[{"name":"other","ok":true}]}`, 0, `did not report "rootfs A/B redundancy"`},
		{"missing check ok", `{"ok":true,"checks":[{"name":"rootfs A/B redundancy"}]}`, 0, `malformed`},
		{"inconsistent overall", `{"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":false}]}`, 0, `failed checks: "rootfs A/B redundancy"`},
		{"duplicate check", `{"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":true},{"name":"rootfs A/B redundancy","ok":true}]}`, 0, `malformed`},
		{"duplicate key", `{"ok":false,"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":true}]}`, 0, `malformed`},
		{"duplicate nested key", `{"ok":true,"checks":[{"name":"rootfs A/B redundancy","ok":false,"ok":true}]}`, 0, `malformed`},
		{"case alias", `{"ok":false,"OK":true,"checks":[{"name":"rootfs A/B redundancy","ok":true}]}`, 0, `malformed`},
		{"trailing json", readyRootfsJSON + ` {}`, 0, `malformed`},
		{"oversized", readyRootfsJSON + strings.Repeat(" ", wendyOSReadinessLimit), 0, `exceeds limit`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := stubWendyOSPreflightBinary(t, fmt.Sprintf("if [ \"$1\" = check ]; then\n printf '%%s' '%s'\n exit %d\nfi\nexit 0\n", tc.response, tc.exit))
			f := newJetsonPreparationFixture(t)
			f.seed(t, rootfsRedundancy, 6, 0)
			f.seed(t, rootfsRetryMax, 6, 3)
			w := newWendyOSUpdater(zap.NewNop())
			w.prepareRootfs = func(ctx context.Context) error {
				recordWendyOSPreflightCall(t, trace, "prepare")
				_, err := f.p.prepare(ctx)
				return err
			}
			err := w.install(context.Background(), "https://example.invalid/update.wendy", nil, func(string, int32) { t.Error("unready engine reached install") })
			if err == nil || !strings.Contains(err.Error(), "firmware-managed") {
				t.Fatalf("legacy refusal: %v", err)
			}
			// The refusal names why the updater verdict did not delegate, so a
			// failing non-rootfs check is not reported only as "reflash".
			if !strings.Contains(err.Error(), "wendyos-update check: ") || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("refusal %q does not carry updater reason %q", err, tc.reason)
			}
			assertWendyOSPreflightCalls(t, trace, "prepare\ncheck\n")
			f.wantVariable(t, rootfsRedundancy, 6, 0)
			f.wantVariable(t, rootfsRetryMax, 6, 3)
			if len(f.writes) != 0 {
				t.Fatalf("legacy repair writes: %v", f.writes)
			}
		})
	}
}

func TestWendyOSReadinessCancellationDoesNotRepairOrInstall(t *testing.T) {
	trace := stubWendyOSPreflightBinary(t, "exec /bin/sleep 60\n")
	w := newWendyOSUpdater(zap.NewNop())
	f := newJetsonPreparationFixture(t)
	f.seed(t, rootfsRedundancy, 6, 0)
	f.seed(t, rootfsRetryMax, 6, 3)
	w.prepareRootfs = func(ctx context.Context) error { _, err := f.p.prepare(ctx); return err }
	// Allow the stub to start even when other test binaries are linking.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	err := w.install(ctx, "https://example.invalid/update.wendy", nil, func(string, int32) { t.Error("cancelled probe reached install") })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("cancelled check: %v after %v", err, time.Since(start))
	}
	assertWendyOSPreflightCalls(t, trace, "check\n")
}

func TestWendyOSReadinessTimeoutRetainsLegacyRefusal(t *testing.T) {
	trace := stubWendyOSPreflightBinary(t, "exec /bin/sleep 60\n")
	f := newJetsonPreparationFixture(t)
	f.seed(t, rootfsRedundancy, 6, 0)
	f.seed(t, rootfsRetryMax, 6, 3)
	w := newWendyOSUpdater(zap.NewNop())
	w.prepareRootfs = func(ctx context.Context) error {
		recordWendyOSPreflightCall(t, trace, "prepare")
		_, err := f.p.prepare(ctx)
		return err
	}
	start := time.Now()
	err := w.install(context.Background(), "https://example.invalid/update.wendy", nil, func(string, int32) { t.Error("unready engine reached install") })
	if err == nil || !strings.Contains(err.Error(), "firmware-managed") || time.Since(start) > wendyOSDetectTimeout+2*time.Second {
		t.Fatalf("bounded fallback: %v after %v", err, time.Since(start))
	}
	if len(f.writes) != 0 {
		t.Fatalf("unexpected firmware writes: %v", f.writes)
	}
	assertWendyOSPreflightCalls(t, trace, "prepare\ncheck\n")
}

func TestWendyOSLegacyRepairsRemainRequired(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		levelAttrs, level, retryAttrs, retries uint32
		writes                                 int
		wantErr                                bool
	}{
		{"ready old engine still needs retry repair", 7, 1, 7, 0, 1, false},
		{"missing persistent level still needs repair", 7, 0, 6, 3, 1, false},
		{"volatile level with missing retry budget", 6, 0, 7, 0, 0, true},
		{"volatile retry budget is not delegable", 7, 1, 6, 0, 0, true},
		{"invalid retry count is not delegable", 6, 0, 7, 4, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := stubWendyOSPreflightBinary(t, "if [ \"$1\" = check ]; then printf '%s' '"+readyRootfsJSON+"'; fi\n")
			f := newJetsonPreparationFixture(t)
			f.seed(t, rootfsRedundancy, tc.levelAttrs, tc.level)
			f.seed(t, rootfsRetryMax, tc.retryAttrs, tc.retries)
			w := newWendyOSUpdater(zap.NewNop())
			w.prepareRootfs = func(ctx context.Context) error { _, err := f.p.prepare(ctx); return err }
			err := w.install(context.Background(), "https://example.invalid/update.wendy", nil, func(string, int32) {})
			if (err != nil) != tc.wantErr {
				t.Fatalf("legacy preparation: %v", err)
			}
			wantCalls := "install\n"
			if tc.wantErr {
				wantCalls = ""
			}
			assertWendyOSPreflightCalls(t, trace, wantCalls)
			if len(f.writes) != tc.writes {
				t.Fatalf("writes %v, want %d", f.writes, tc.writes)
			}
			if !tc.wantErr {
				f.wantVariable(t, rootfsRedundancy, tc.levelAttrs, 1)
				f.wantVariable(t, rootfsRetryMax, tc.retryAttrs, 3)
			}
		})
	}
}

// A wording change to the updater's check name silently turns delegation back
// into a refusal; the verdict log is what makes either outcome visible.
func TestWendyOSReadinessVerdictIsLogged(t *testing.T) {
	for _, tc := range []struct {
		name, response, message, reason string
		wantErr                         bool
	}{
		{"delegate", readyRootfsJSON, "wendyos-update check confirmed readiness; delegating firmware-managed rootfs redundancy to the updater", "", false},
		{"refuse renamed check", `{"ok":true,"checks":[{"name":"rootfs slot redundancy","ok":true}]}`, "wendyos-update check did not confirm readiness; refusing the OS update", `did not report "rootfs A/B redundancy"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubWendyOSPreflightBinary(t, "if [ \"$1\" = check ]; then printf '%s' '"+tc.response+"'; fi\n")
			f := newJetsonPreparationFixture(t)
			f.seed(t, rootfsRedundancy, 6, 0)
			f.seed(t, rootfsRetryMax, 6, 3)
			core, logs := observer.New(zap.InfoLevel)
			w := newWendyOSUpdater(zap.New(core))
			w.prepareRootfs = func(ctx context.Context) error { _, err := f.p.prepare(ctx); return err }
			err := w.install(context.Background(), "https://example.invalid/update.wendy", nil, func(string, int32) {})
			if (err != nil) != tc.wantErr {
				t.Fatalf("install: %v", err)
			}
			entries := logs.FilterMessage(tc.message).All()
			if len(entries) != 1 {
				t.Fatalf("verdict log %q: got %d entries in %v", tc.message, len(entries), logs.All())
			}
			if reason, _ := entries[0].ContextMap()["reason"].(string); !strings.Contains(reason, tc.reason) || (tc.reason == "") != (reason == "") {
				t.Fatalf("verdict reason = %q, want %q", reason, tc.reason)
			}
		})
	}
}
