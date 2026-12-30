package buildpreflight

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestPreflightIndependentFailures(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := DefaultProbes()
	p.AvailableBytes = func(string) (int64, bool) { return 1, true }
	p.LookPath = func(string) (string, error) { return "/fake/docker", nil }
	p.Run = func(_ context.Context, name string, args ...string) error {
		if name != "/fake/docker" || !slices.Equal(args, []string{"buildx", "version"}) {
			t.Fatalf("unexpected probe %q %q", name, args)
		}
		return errors.New("no plugin")
	}
	version := &agentpb.GetAgentVersionResponse{ContainerStorage: &agentpb.DiskPartition{Mountpoint: "/data", TotalBytes: 1024, UsedBytes: 1024}}
	err := p.CheckImage(t.Context(), " DOCKER ", version)
	var failure *Failure
	if !errors.As(err, &failure) || len(failure.Causes) != 3 || !errors.Is(err, ErrBuildxMissing) || !errors.Is(err, ErrBuilderUnavailable) || !errors.Is(err, ErrDiskSpaceLow) {
		t.Fatalf("missing independent blockers: %v", err)
	}
	var disk *SpaceError
	if !errors.As(failure.Causes[1], &disk) || !disk.Device || disk.Path != "/data" {
		t.Fatalf("missing device details: %v", err)
	}
	p.Run = func(context.Context, string, ...string) error { t.Fatal("toolchain queried docker"); return nil }
	err = p.CheckToolchain(t.Context(), t.TempDir(), version)
	if !errors.As(err, &failure) || len(failure.Causes) != 2 {
		t.Fatalf("toolchain failures: %v", err)
	}
}

func TestPreflightHeadless(t *testing.T) {
	d := DefaultDocker()
	if d.Open != nil || d.Install != nil || d.Log != nil {
		t.Fatal("unexpected interactive Docker hooks")
	}
	d.HostOS = "darwin"
	d.Runtimes = []Runtime{{Name: "Test runtime", App: t.TempDir()}}
	d.VersionOK = func(context.Context) bool { return false }
	d.LookPath = func(string) (string, error) { return "docker", nil }
	if err := d.Ensure(t.Context()); !errors.Is(err, ErrBuilderUnavailable) {
		t.Fatalf("stopped daemon: %v", err)
	}
	a := DefaultApple()
	if a.Confirm != nil || a.Starting != nil || a.Started != nil {
		t.Fatal("unexpected interactive Apple hooks")
	}
	a.GOOS, a.GOARCH = "darwin", "arm64"
	a.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	if err := a.ForBuilder(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := a.ForBuilder(t.Context(), " Apple-Container "); !errors.Is(err, ErrBuilderUnavailable) {
		t.Fatalf("explicit Apple: %v", err)
	}
}

func TestPreflightTimeoutAndCancellation(t *testing.T) {
	p := DefaultProbes()
	p.AvailableBytes = func(string) (int64, bool) { return 0, false }
	p.LookPath = func(string) (string, error) { return "docker", nil }
	p.ProbeTimeout = time.Millisecond
	p.Run = func(ctx context.Context, _ string, _ ...string) error { <-ctx.Done(); return ctx.Err() }
	if err := p.CheckImage(t.Context(), "docker", nil); err != nil {
		t.Fatalf("inconclusive probe: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Prepare(ctx, "apple-container", nil, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
