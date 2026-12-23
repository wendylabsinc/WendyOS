package services

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// stubBuildkitUnit fakes systemctl and returns the verbs run on the unit.
func stubBuildkitUnit(t *testing.T, loadState string, verbErr error) *[]string {
	t.Helper()
	var verbs []string
	orig := systemctlFn
	t.Cleanup(func() { systemctlFn = orig })
	systemctlFn = func(ctx context.Context, args ...string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if args[0] == "show" {
			return []byte(loadState + "\n"), nil
		}
		verbs = append(verbs, strings.Join(args, " "))
		return []byte("Job failed.\n"), verbErr
	}
	return &verbs
}

func TestSyncBuildkit(t *testing.T) {
	for _, tc := range []struct {
		name, loadState string
		role            bool
		want            []string
	}{
		{"role on", "loaded", true, []string{"start wendyos-buildkit.service"}},
		{"role off", "loaded", false, []string{"stop wendyos-buildkit.service"}},
		{"no unit", "not-found", true, nil},
		{"masked unit", "masked", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verbs := stubBuildkitUnit(t, tc.loadState, nil)
			dir := t.TempDir()
			if tc.role {
				if err := os.WriteFile(filepath.Join(dir, buildHostEnabledFile), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := SyncBuildkit(dir); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(*verbs, tc.want) {
				t.Fatalf("systemctl ran %q, want %q", *verbs, tc.want)
			}
		})
	}
}

func TestSyncBuildkit_RemovesBuildsOfThePreviousOwner(t *testing.T) {
	stop, start := "stop wendyos-buildkit.service", "start wendyos-buildkit.service"
	failure := errors.New("exit status 1")
	for _, tc := range []struct {
		name, loadState  string
		role, sameOwner  bool
		showErr, verbErr error
		want             []string
		kept, retries    bool
	}{
		{name: "role off", loadState: "loaded", want: []string{stop, stop}},
		{name: "new owner turns the role on", loadState: "loaded", role: true, want: []string{stop, start}},
		{name: "masked unit", loadState: "masked", want: []string{stop}},
		{name: "host without the unit", loadState: "not-found"},
		{name: "same owner", loadState: "loaded", sameOwner: true, want: []string{stop}, kept: true},
		{name: "BuildKit does not stop", loadState: "loaded", verbErr: failure, want: []string{stop}, kept: true, retries: true},
		{name: "systemctl fails", showErr: failure, kept: true, retries: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verbs := stubBuildkitUnit(t, tc.loadState, tc.verbErr)
			if tc.showErr != nil {
				systemctlFn = func(context.Context, ...string) ([]byte, error) { return nil, tc.showErr }
			}
			dir := stubBuilds(t)
			marker := filepath.Join(dir, buildDataStaleFile)
			if tc.sameOwner {
				if err := os.Remove(marker); err != nil {
					t.Fatal(err)
				}
			}
			if tc.role {
				if err := os.WriteFile(filepath.Join(dir, buildHostEnabledFile), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := SyncBuildkit(dir); (err != nil) != tc.retries {
				t.Fatalf("err = %v", err)
			}
			if !slices.Equal(*verbs, tc.want) {
				t.Errorf("systemctl ran %q, want %q", *verbs, tc.want)
			}
			for path, want := range map[string]bool{
				filepath.Join(buildContextsDir, "app"): tc.kept, filepath.Join(buildCacheDir, "app"): tc.kept,
				buildCacheDir: true, marker: tc.retries,
			} {
				if got := fileExists(path); got != want {
					t.Errorf("%s exists = %v, want %v", path, got, want)
				}
			}
		})
	}
}

func TestBuilderEnabled_WaitsForTheRemovalOfPastBuilds(t *testing.T) {
	stubBuildkitUnit(t, "loaded", nil)
	dir := stubBuilds(t)
	svc := NewBuildService(zap.NewNop(), BuildServiceOptions{ConfigPath: dir})
	if err := os.WriteFile(filepath.Join(dir, buildHostEnabledFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if svc.builderEnabled() {
		t.Fatal("a build was accepted next to the previous owner's data")
	}
	if err := SyncBuildkit(dir); err != nil {
		t.Fatal(err)
	}
	if !svc.builderEnabled() {
		t.Fatal("builds must be accepted after the removal")
	}
}

// stubBuilds creates sources and a cache, the cache behind a link, and returns a
// config directory marked after a change of owner.
func stubBuilds(t *testing.T) string {
	t.Helper()
	contexts, cache := buildContextsDir, buildCacheDir
	t.Cleanup(func() { buildContextsDir, buildCacheDir = contexts, cache })
	data, configPath := t.TempDir(), t.TempDir()
	buildContextsDir, buildCacheDir = filepath.Join(data, "sources"), filepath.Join(data, "cache")
	for _, dir := range []string{buildContextsDir, filepath.Join(data, "disk")} {
		if err := os.MkdirAll(filepath.Join(dir, "app"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(data, "disk"), buildCacheDir); err != nil {
		t.Fatal(err)
	}
	if err := ResetBuildHost(configPath); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestSyncBuildkit_ReportsSystemctlOutput(t *testing.T) {
	stubBuildkitUnit(t, "loaded", errors.New("exit status 1"))
	if err := SyncBuildkit(t.TempDir()); err == nil || !strings.Contains(err.Error(), "Job failed.") {
		t.Fatalf("got %v, want systemctl's output", err)
	}
}

func TestSetBuildHostEnabled_SyncsBuildkitAfterTheMarkerChanges(t *testing.T) {
	var svc *BuildService
	var seen []bool
	svc = NewBuildService(zap.NewNop(), BuildServiceOptions{ConfigPath: t.TempDir(), SyncBuildkit: func() error {
		seen = append(seen, svc.builderEnabled())
		return nil
	}})
	for _, enabled := range []bool{true, false} {
		if _, err := svc.SetBuildHostEnabled(ctxWithIdentity(t, "urn:wendy:org:2:user:alice"),
			&agentpbv2.SetBuildHostEnabledRequest{Enabled: enabled}); err != nil {
			t.Fatal(err)
		}
	}
	if want := []bool{true, false}; !slices.Equal(seen, want) {
		t.Fatalf("marker at sync = %v, want %v", seen, want)
	}
}

func TestSetBuildHostEnabled_AnInterruptedCommandStillStartsBuildkit(t *testing.T) {
	verbs := stubBuildkitUnit(t, "loaded", nil)
	dir := t.TempDir()
	svc := NewBuildService(zap.NewNop(), BuildServiceOptions{ConfigPath: dir, SyncBuildkit: func() error { return SyncBuildkit(dir) }})
	ctx, cancel := context.WithCancel(ctxWithIdentity(t, "urn:wendy:org:2:user:alice"))
	cancel()
	if _, err := svc.SetBuildHostEnabled(ctx, &agentpbv2.SetBuildHostEnabledRequest{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"start wendyos-buildkit.service"}; !slices.Equal(*verbs, want) {
		t.Fatalf("systemctl ran %q, want %q", *verbs, want)
	}
}

func TestSetBuildHostEnabled_ReportsAFailedSync(t *testing.T) {
	svc := NewBuildService(zap.NewNop(), BuildServiceOptions{ConfigPath: t.TempDir(), SyncBuildkit: func() error {
		return errors.New("no space left on device")
	}})
	_, err := svc.SetBuildHostEnabled(ctxWithIdentity(t, "urn:wendy:org:2:user:alice"),
		&agentpbv2.SetBuildHostEnabledRequest{Enabled: true})
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("got %v, want Internal with the cause", err)
	}
}
