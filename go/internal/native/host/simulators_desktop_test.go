//go:build (darwin && !ios) || (linux && !android) || windows

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/simulator"
)

// Prove host, embedded MCP and named selectors share the same registry and
// recovery policy. The stale profile stops verification before any emulator
// or network service may be contacted.
func TestSimulatorHostSharesRegistryAndRejectsStaleNamedTarget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", dir)
	image := filepath.Join(dir, "sample.img")
	if err := os.WriteFile(image, []byte("test disk"), 0600); err != nil {
		t.Fatal(err)
	}
	const name = "host-test"
	ctx := t.Context()
	info, err := simulatorBackend().Create(ctx, simulator.CreateOptions{Name: name, Profile: vm.RobotKindGo2, Image: image, DiskGiB: 1})
	if err != nil || info.Name != name || info.Device != "vm:"+name || info.Profile != vm.RobotKindGo2 {
		t.Fatalf("create result: %+v %v", info, err)
	}
	items, err := Simulators().Backend().List(ctx)
	if err != nil || len(items) != 1 || items[0].Name != name {
		t.Fatalf("list: %+v %v", items, err)
	}
	store, err := vm.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateRobotProfile(name, func(p *vm.RobotProfile) error {
		p.SourceDigest = "sha256:" + strings.Repeat("1", 64)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := simulatorBackend().Start(ctx, name); managedvm.RecoveryFor(err) != managedvm.UpdateRuntime {
		t.Fatalf("start accepted stale profile: %v", err)
	}
	agent, lite, matched, err := transport().DialNamed(ctx, info.Device)
	if !matched || agent != nil || lite != nil || managedvm.RecoveryFor(err) != managedvm.UpdateRuntime {
		t.Fatalf("named selection bypassed VM preflight: matched=%t err=%v", matched, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := simulatorBackend().UpdateAgent(canceled, name); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled repair: %v", err)
	}
	if err := simulatorBackend().Delete(ctx, name); err != nil {
		t.Fatal(err)
	}
}
