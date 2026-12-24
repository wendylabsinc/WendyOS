package backend

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

func TestNearbyScanDoesNotBlockDeviceOperations(t *testing.T) {
	b := newTestBackend()
	started, release := make(chan struct{}), make(chan struct{})
	b.discoverNearby = func(ctx context.Context) ([]discovery.Target, error) {
		close(started)
		select {
		case <-release:
			return []discovery.Target{{Name: "ser9"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer b.resetNearbyDiscovery(true)
	scan := make(chan error, 1)
	go func() { _, err := b.Nearby(); scan <- err }()
	<-started
	// The same lock guards camera requests and both connection commit stages.
	operation := make(chan struct{})
	go func() { _, done := b.begin(); done(); close(operation) }()
	select {
	case <-operation:
	case <-time.After(time.Second):
		t.Fatal("device operation blocked behind nearby scan")
	}
	close(release)
	if err := <-scan; err != nil {
		t.Fatal(err)
	}
}

func TestNearbyScopeChangeDiscardsLateResults(t *testing.T) {
	b := newTestBackend()
	started, release := make(chan struct{}), make(chan struct{})
	b.discoverNearby = func(context.Context) ([]discovery.Target, error) {
		close(started)
		<-release
		return []discovery.Target{{Name: "old-account"}}, nil
	}
	result := make(chan error, 1)
	go func() {
		devices, err := b.Nearby()
		if len(devices) > 0 {
			result <- errors.New("returned stale devices")
			return
		}
		result <- err
	}()
	<-started
	b.resetNearbyDiscovery(true)
	b.allowNearbyDiscovery()
	close(release)
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("late result: %v", err)
	}
}

func TestNearbyBackgroundCancelsAndBlocksScans(t *testing.T) {
	b := newTestBackend()
	started := make(chan struct{})
	b.discoverNearby = func(ctx context.Context) ([]discovery.Target, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	result := make(chan error, 1)
	go func() { _, err := b.Nearby(); result <- err }()
	<-started
	if err := b.SetMobileState(false, "", ""); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("scan not canceled")
	}
	if _, err := b.Nearby(); !errors.Is(err, context.Canceled) {
		t.Fatalf("background scan: %v", err)
	}
	b.allowNearbyDiscovery()
	b.discoverNearby = func(context.Context) ([]discovery.Target, error) {
		return []discovery.Target{{Name: "new-scope"}}, nil
	}
	devices, err := b.Nearby()
	if err != nil || len(devices) != 1 || devices[0].Name != "new-scope" {
		t.Fatalf("foreground scan: %v %v", devices, err)
	}
}

func TestNearbyEmptyScanReturnsAnArray(t *testing.T) {
	b := newTestBackend()
	b.discoverNearby = func(context.Context) ([]discovery.Target, error) { return nil, nil }
	devices, err := b.Nearby()
	if err != nil || devices == nil || len(devices) != 0 {
		t.Fatalf("empty scan returned %#v, %v; want a non-nil empty slice", devices, err)
	}
}
