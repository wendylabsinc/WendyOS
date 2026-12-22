//go:build darwin || linux || windows

package installjobs

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/onboarding"
)

func TestInstallJobFingerprintBindsObservedIdentity(t *testing.T) {
	base := onboarding.Target{ID: "/dev/test", Name: "Example SSD", Capacity: 64000000000, Removable: true, Identity: "serial-123"}
	fingerprintInstallTarget(&base)
	if len(base.Fingerprint) != 64 {
		t.Fatal("missing confirmation fingerprint")
	}
	for _, change := range []func(*onboarding.Target){
		func(t *onboarding.Target) { t.Identity = "serial-456" },
		func(t *onboarding.Target) { t.ID = "/dev/other" },
		func(t *onboarding.Target) { t.Capacity++ },
		func(t *onboarding.Target) { t.Removable = false },
		func(t *onboarding.Target) { t.USBECID = "another-chip" },
	} {
		changed := base
		change(&changed)
		fingerprintInstallTarget(&changed)
		if changed.Fingerprint == base.Fingerprint {
			t.Fatal("changed target retained authorization token")
		}
	}
	again := base
	fingerprintInstallTarget(&again)
	if again.Fingerprint != base.Fingerprint {
		t.Fatal("fingerprint is not stable")
	}
}

// An embedded app can inspect and verify a job. Even a fully authorized
// target must stay unqueued until a host with a trusted worker resumes it.
func TestEmbeddedBackendRequiresTrustedWorker(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	ctx := context.Background()
	embedded := Backend(nil)
	if embedded.Plan == nil || embedded.Drives == nil || embedded.Start == nil || embedded.Status == nil || embedded.Resume == nil {
		t.Fatal("missing embedded installation method")
	}
	if _, err := embedded.Status(ctx, "../other"); err == nil || !strings.Contains(err.Error(), "invalid installation job ID") {
		t.Fatalf("job ID validation: %v", err)
	}
	if p, err := embedded.Plan(ctx, onboarding.Options{DeviceType: LinuxDesktopValue}); err != nil || p.Method != "agent" {
		t.Fatalf("agent plan = %+v, %v", p, err)
	}

	hooks := Hooks(nil)
	if hooks.Launch != nil || hooks.Ready != nil {
		t.Fatal("embedded installer supplied a worker")
	}
	hooks.Plan = func(context.Context, onboarding.Options) (*onboarding.Plan, error) {
		return &onboarding.Plan{Method: "removable-media", DeviceType: "raspberry-pi-5", Version: "1.2.3", Target: &onboarding.Drive{ID: "synthetic"}, ArtifactURL: "https://example.invalid/image", ArtifactSHA256: strings.Repeat("a", 64)}, nil
	}
	hooks.Probe = func(context.Context, *onboarding.Job) (*onboarding.Target, error) {
		return &onboarding.Target{ID: "synthetic", Fingerprint: "observed"}, nil
	}
	prepared := WithHooks(hooks)
	job, err := prepared.Start(ctx, onboarding.StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	opts := onboarding.ResumeOptions{JobID: job.ID}
	if j, err := prepared.Resume(ctx, opts); err != nil || j.State != onboarding.JobAwaitingErase {
		t.Fatalf("target probe = %+v, %v", j, err)
	}
	reject := func(b onboarding.Backend, want string) {
		t.Helper()
		if _, err := b.Resume(ctx, opts); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("resume error = %v, want %s", err, want)
		}
		j, err := embedded.Status(ctx, job.ID)
		if err != nil || j.State != onboarding.JobAwaitingErase || j.EraseAuthorizedAt != nil {
			t.Fatalf("unexpected authorization = %+v, %v", j, err)
		}
	}
	reject(embedded, "explicit erase confirmation")
	opts.ConfirmErase = true
	opts.TargetID = "observed"
	reject(embedded, "confirm_internal")
	opts.ConfirmInternal = true
	reject(embedded, "installer execution unavailable")
	ready, launched := false, false
	hooks.Launch = func(context.Context, *onboarding.Job) error {
		if !ready {
			t.Fatal("launched without privilege check")
		}
		launched = true
		return nil
	}
	reject(WithHooks(hooks), "installer execution unavailable")
	hooks.Ready = func(context.Context, *onboarding.Job) error { ready = true; return nil }
	if j, err := WithHooks(hooks).Resume(ctx, opts); err != nil || !launched || j.State != onboarding.JobQueued {
		t.Fatalf("trusted worker resume = %+v, %v", j, err)
	}
}

func TestHooksRejectSocketOverrideAndCancelledProbe(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "/synthetic/socket")
	hooks := Hooks(nil)
	if _, err := hooks.Verify(context.Background(), nil, onboarding.ResumeOptions{Address: "test.invalid"}); err == nil || !strings.Contains(err.Error(), "WENDY_AGENT_SOCKET") {
		t.Fatalf("verification override: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := hooks.Probe(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("probe error = %v", err)
	}
}
