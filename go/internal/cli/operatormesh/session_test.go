package operatormesh

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
)

func TestOperatorEndpointStateNormalRestartAndContexts(t *testing.T) {
	operator, err := meshoperator.ParsePrincipal("spiffe://wendy.sh/tenant/11111111-1111-4111-8111-111111111111/operator/auth0%7Calice")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	first, release, err := reserveEndpoint(directory, operator)
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	next, release, err := reserveEndpoint(directory, operator)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if first.Revision != 1 || next.Revision != 2 || first.Instance != next.Instance {
		t.Fatal("restart changed instance or failed to advance durable revision")
	}
	otherDirectory := t.TempDir()
	other, release, err := reserveEndpoint(otherDirectory, operator)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if other.Instance == first.Instance {
		t.Fatal("separate CLI installation reused an endpoint instance")
	}
	// Ordinary concurrent invocations serialize allocation through the portable
	// file lock; the future broker can retain one of these owners for all clients.
	const callers = 4
	outcomes := make(chan endpointState, callers)
	failures := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state, release, err := reserveEndpoint(directory, operator)
			if err != nil {
				failures <- err
				return
			}
			outcomes <- state
			release()
		}()
	}
	wg.Wait()
	close(outcomes)
	close(failures)
	for err := range failures {
		t.Fatal(err)
	}
	revisions := map[uint64]bool{}
	for state := range outcomes {
		if state.Instance != first.Instance {
			t.Fatal("concurrent allocation changed persistent instance")
		}
		revisions[state.Revision] = true
	}
	if len(revisions) != callers {
		t.Fatal("concurrent invocations repeated a revision")
	}
}

func TestCarrierReadinessWithoutPeers(t *testing.T) {
	session := &Session{started: true, runDone: make(chan struct{}), initialScanDone: make(chan struct{})}
	lanUp := true
	session.setSourceReady("usb", nil, nil)
	session.setSourceReady("tcp", func() bool { return lanUp }, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := session.WaitForStartup(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("returned before the Bluetooth attempt finished: %v", err)
	}
	session.setSourceReady("ble", func() bool { return true }, nil)
	close(session.initialScanDone)
	if err := session.WaitForStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := session.ReadyCarriers(); !slices.Equal(got, []string{"ble", "tcp"}) {
		t.Fatal(got)
	}
	session.setSourceReady("ble", nil, nil)
	if got := session.ReadyCarriers(); !slices.Equal(got, []string{"tcp"}) {
		t.Fatal(got)
	}
	lanUp = false
	if got := session.ReadyCarriers(); got == nil || len(got) != 0 {
		t.Fatalf("lost LAN still reported after scan: %v", got)
	}
}

func TestCarrierReasonClearsOnRecovery(t *testing.T) {
	s := &Session{initialScanDone: make(chan struct{})}
	close(s.initialScanDone)
	s.setSourceReady("ble", nil, scan.PermissionDenied)
	if s.CarrierStatus().CarrierReasons["ble"] != "bluetooth_permission_denied" {
		t.Fatal("missing permission failure")
	}
	s.setSourceReady("ble", func() bool { return true }, nil)
	got := s.CarrierStatus()
	if len(got.CarrierReasons) != 0 || len(got.UnavailableCarriers) != 0 || !slices.Equal(got.OperatorCarriers, []string{"ble"}) {
		t.Fatal(got)
	}
}

func TestPartialReadinessTracksLiveSources(t *testing.T) {
	s := &Session{initialScanDone: make(chan struct{}), partialReadyAt: time.Now().Add(-time.Second)}
	if got := s.ReadyCarriers(); got != nil {
		t.Fatalf("unfinished scan reported all carriers failed: %v", got)
	}
	s.setSourceReady("tcp", func() bool { return true }, nil)
	if got := s.ReadyCarriers(); !slices.Equal(got, []string{"tcp"}) {
		t.Fatalf("missing ready carrier: %v", got)
	}
	s.setSourceReady("tcp", nil, nil)
	if got := s.ReadyCarriers(); got != nil {
		t.Fatalf("lost carrier reported during scan: %v", got)
	}
	s.setSourceReady("ble", func() bool { return true }, nil)
	close(s.initialScanDone)
	if got := s.ReadyCarriers(); !slices.Equal(got, []string{"ble"}) {
		t.Fatalf("missing late carrier: %v", got)
	}
}
