package simulator_test

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/simulator"
)

func TestStoreBoundary(t *testing.T) {
	root := t.TempDir()
	backend := simulator.NewBackend(func() (*simulator.Store, error) { return &simulator.Store{Root: root}, nil }, nil)
	if entries, err := backend.List(t.Context()); err != nil || len(entries) != 0 {
		t.Fatalf("empty inventory: %v, %v", entries, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := backend.Delete(ctx, "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete returned %v", err)
	}
	if _, err := backend.Create(t.Context(), simulator.CreateOptions{Name: "demo", Profile: "generic", DiskGiB: 4}); err == nil {
		t.Fatal("created without provisioning policy")
	}
	if _, err := simulator.Request(t.Context(), "demo", "/api/arbitrary"); err == nil {
		t.Fatal("unknown route accepted")
	}
}
