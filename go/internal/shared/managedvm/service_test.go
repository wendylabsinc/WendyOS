package managedvm

import (
	"context"
	"errors"
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

func TestRecoveryForUsesWrappedErrorTypes(t *testing.T) {
	if got := RecoveryFor(fmt.Errorf("start: %w", &SourceMismatchError{Name: "g1", RuntimeName: "G1"})); got != 1 {
		t.Fatalf("runtime recovery=%d", got)
	}
	if got := RecoveryFor(fmt.Errorf("start: %w", &AgentCapabilityError{Name: "g1"})); got != 2 {
		t.Fatalf("agent recovery=%d", got)
	}
	if got := RecoveryFor(fmt.Errorf("pins a different runtime")); got != 0 {
		t.Fatal("inferred recovery from text")
	}
	if got := RecoveryFor(nil); got != 0 {
		t.Fatal("success has a recovery")
	}
}

type testCloser struct{ closed bool }

func (c *testCloser) Close() error { c.closed = true; return nil }

func testService(t *testing.T, profile string, adapters Adapters) (Service, *vm.Store) {
	t.Helper()
	store := &vm.Store{Root: t.TempDir()}
	if err := store.CreateFrom("sample", strings.NewReader("disk"), 4, 1024, vm.Meta{Profile: profile}); err != nil {
		t.Fatal(err)
	}
	service := NewService(adapters)
	service.Robots.Store = func() (*vm.Store, error) { return store, nil }
	return service, store
}

func TestStartWaitsForTheRightGuestAndReleasesConnection(t *testing.T) {
	for _, profile := range []string{"", vm.ProfileWendyLite, vm.ProfileWendyLiteNative} {
		t.Run("guest-"+profile, func(t *testing.T) {
			var closed testCloser
			var agent, lite int
			const address = "127.0.0.1:52341"
			service, _ := testService(t, profile, Adapters{
				Boot: func(context.Context, string) (string, bool, error) { return address, true, nil },
				Agent: func(_ context.Context, name, addr string, booting bool) (*grpcclient.AgentConnection, error) {
					if name != "sample" || addr != address || !booting {
						t.Fatal("guest selection changed")
					}
					agent++
					conn := &grpcclient.AgentConnection{SimulatorName: name}
					conn.AddCloser(&closed)
					return conn, nil
				},
				Lite: func(_ context.Context, name, addr string) (*models.ExternalDevice, error) {
					if name != "sample" || addr != address {
						t.Fatal("Lite selection changed")
					}
					lite++
					return &models.ExternalDevice{ID: "vm:sample"}, nil
				},
			})
			info, err := service.Backend().Start(context.Background(), "sample")
			if err != nil || info.Name != "sample" {
				t.Fatalf("start: %+v %v", info, err)
			}
			if vm.IsLiteProfile(profile) {
				if lite != 1 || agent != 0 {
					t.Fatal("Lite used the wrong boot path")
				}
			} else if agent != 1 || lite != 0 || !closed.closed {
				t.Fatal("guest agent connection was not released")
			}
		})
	}
}

func TestPinnedRuntimeMismatchIsAnExplicitRepair(t *testing.T) {
	var boots int
	var closed testCloser
	service, store := testService(t, "", Adapters{
		Boot: func(context.Context, string) (string, bool, error) { boots++; return "127.0.0.1:52341", true, nil },
		Agent: func(context.Context, string, string, bool) (*grpcclient.AgentConnection, error) {
			wrong := &grpcclient.AgentConnection{SimulatorName: "another"}
			wrong.AddCloser(&closed)
			return wrong, nil
		},
	})
	pin, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "old")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRobotProfile("sample", pin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(context.Background(), "sample"); RecoveryFor(err) != UpdateRuntime {
		t.Fatalf("start missing recovery: %v", err)
	}
	if err := service.RestartRuntime(context.Background(), "sample"); RecoveryFor(err) != UpdateRuntime {
		t.Fatalf("restart missing recovery: %v", err)
	}
	if boots != 0 {
		t.Fatal("booted before validating runtime")
	}
	if err := service.UpdateRuntime(context.Background(), "sample"); err == nil || boots != 1 || !closed.closed {
		t.Fatalf("foreign agent was not rejected and closed: %v", err)
	}
	got, ok, err := store.ReadRobotProfile("sample")
	if err != nil || !ok || got != pin {
		t.Fatalf("changed pin on rejected update: %+v %v", got, err)
	}
}

func TestCanceledOperationsAndMissingProfilesNeverBoot(t *testing.T) {
	service, _ := testService(t, "", Adapters{Boot: func(context.Context, string) (string, bool, error) {
		t.Fatal("unexpected boot")
		return "", false, nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := service.Start(ctx, "sample"); !errors.Is(err, context.Canceled) {
		t.Fatalf("start: %v", err)
	}
	for _, operation := range []func(context.Context, string) error{service.UpdateRuntime, service.RestartRuntime} {
		if err := operation(ctx, "sample"); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation: %v", err)
		}
		if err := operation(context.Background(), "sample"); !errors.Is(err, vm.ErrRobotProfileMissing) {
			t.Fatalf("missing profile: %v", err)
		}
	}
}
