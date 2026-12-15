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
