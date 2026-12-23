package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
)

func TestCarrierFailureCannotBeMaskedByHealthyUplink(t *testing.T) {
	var h meshCarrierHealth
	epoch := h.begin("nan", []string{"nan"})
	sharing := services.LocalMeshRuntimeStatus{Available: true, State: "local", Detail: "healthy independent uplink", AuthenticatedPeers: 2, GatewayPrincipal: "fixture-445"}
	if state := h.status(sharing); state.State != "initializing" {
		t.Fatalf("before readiness: %+v", state)
	}
	h.report(epoch, "nan", localmesh.CarrierStatus{Err: errors.New("ndi-create wnanndi0: FAIL")})
	state := h.status(sharing)
	if state.State != "failed" || !strings.Contains(state.Carriers["nan"], "fault (ndi-create wnanndi0: FAIL)") || !strings.Contains(state.Detail, "Internet sharing: local (healthy independent uplink)") || state.AuthenticatedPeers != 2 || state.GatewayPrincipal != "fixture-445" {
		t.Fatalf("masked carrier failure: %+v", state)
	}
	// Neither an initializing callback nor another outer runtime attempt is
	// evidence of recovery. Only setup-complete readiness can clear failure.
	h.report(epoch, "nan", localmesh.CarrierStatus{})
	epoch = h.begin("nan", []string{"nan"})
	if state := h.status(sharing); state.State != "failed" {
		t.Fatalf("retry cleared error: %+v", state)
	}
	h.report(epoch, "nan", localmesh.CarrierStatus{Ready: true})
	if state := h.status(sharing); state.State != "mesh-active" || strings.Contains(state.Carriers["nan"], "FAIL") {
		t.Fatalf("not recovered: %+v", state)
	}
}

func TestCarrierPartialFailureTCPOnlyAndSharingError(t *testing.T) {
	var h meshCarrierHealth
	epoch := h.begin("tcp-nan", []string{"tcp", "nan"})
	h.report(epoch, "tcp", localmesh.CarrierStatus{Ready: true})
	h.report(epoch, "nan", localmesh.CarrierStatus{Err: errors.New("radio busy")})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "degraded" || !strings.Contains(state.Carriers["tcp"], "ok") {
		t.Fatalf("partial transport: %+v", state)
	}
	// Disabling every radio leaves configured TCP usable, not failed.
	epoch = h.begin("tcp-only", []string{"tcp"})
	h.report(epoch, "tcp", localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "mesh-active" {
		t.Fatalf("TCP-only: %+v", state)
	}
	sharing := services.LocalMeshRuntimeStatus{Available: true, State: "error", Detail: "signed gateway expired", AuthenticatedPeers: 3, GatewayPrincipal: "fixture-358"}
	state := h.status(sharing)
	if state.State != "degraded" || !strings.Contains(state.Detail, "signed gateway expired") || state.AuthenticatedPeers != 3 || state.GatewayPrincipal != "fixture-358" {
		t.Fatalf("sharing error hidden: %+v", state)
	}
}

func TestReadyBLEIsActiveWhileLANHasNoEligibleInterface(t *testing.T) {
	var h meshCarrierHealth
	epoch := h.begin("wifi-ble", []string{"ble", "ethernet"})
	sharing := services.LocalMeshRuntimeStatus{Available: true, State: "roaming", AuthenticatedPeers: 2, GatewayPrincipal: "verified-donor"}
	h.report(epoch, "ethernet", localmesh.CarrierStatus{Waiting: true, Detail: "waiting for an eligible LAN interface"})
	if state := h.status(sharing); state.State != "initializing" {
		t.Fatalf("no carrier is ready yet: %+v", state)
	}
	h.report(epoch, "ble", localmesh.CarrierStatus{Ready: true})
	state := h.status(sharing)
	if state.State != "mesh-active" || state.AuthenticatedPeers != 2 || state.GatewayPrincipal != sharing.GatewayPrincipal ||
		state.Carriers["ble"] != "ok" || state.Carriers["ethernet"] != "waiting (waiting for an eligible LAN interface)" {
		t.Fatalf("working BLE was hidden by a missing LAN interface: %+v", state)
	}
	// A real error is still degraded, even though the BLE data path works.
	h.report(epoch, "ethernet", localmesh.CarrierStatus{Err: errors.New("listener bind failed")})
	if state := h.status(sharing); state.State != "degraded" {
		t.Fatalf("LAN failure was hidden by ready BLE: %+v", state)
	}
}

func TestCarrierDisableRejectsStaleNotifications(t *testing.T) {
	var h meshCarrierHealth
	old := h.begin("nan", []string{"nan"})
	h.report(old, "nan", localmesh.CarrierStatus{Ready: true})
	h.end(old)
	h.report(old, "nan", localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.Available || state.State != "" {
		t.Fatalf("disabled status resurrected: %+v", state)
	}
	current := h.begin("ble", []string{"ble"})
	h.report(old, "nan", localmesh.CarrierStatus{Err: errors.New("late failure")})
	h.end(old)
	h.report(current, "ble", localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "mesh-active" || state.Carriers["nan"] != "" {
		t.Fatalf("old epoch overwrote new: %+v", state)
	}
}

func TestCarrierSupervisorWaitsForRealReadinessAndRejectsOldAttempt(t *testing.T) {
	var h meshCarrierHealth
	epoch := h.begin("nan", []string{"nan"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type attempt struct {
		report func(localmesh.CarrierStatus)
		result chan error
	}
	attempts := make(chan attempt, 2)
	updates := make(chan localmesh.CarrierStatus, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMeshCarrier(ctx, time.Millisecond, func(v localmesh.CarrierStatus) { h.report(epoch, "nan", v); updates <- v }, func(ctx context.Context, report func(localmesh.CarrierStatus)) error {
			a := attempt{report: report, result: make(chan error, 1)}
			attempts <- a
			select {
			case err := <-a.result:
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	next := func() attempt {
		t.Helper()
		select {
		case a := <-attempts:
			return a
		case <-time.After(time.Second):
			t.Fatal("retry never started")
			return attempt{}
		}
	}
	first := next()
	first.result <- errors.New("two NDI capacity")
	select {
	case status := <-updates:
		if status.Err == nil {
			t.Fatal("failure not reported")
		}
	case <-time.After(time.Second):
		t.Fatal("no failure notification")
	}
	second := next()
	first.report(localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "failed" {
		t.Fatalf("retry or old callback cleared failure: %+v", state)
	}
	second.report(localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "mesh-active" {
		t.Fatalf("real readiness ignored: %+v", state)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("supervisor failed to drain")
	}
}

func TestMissingCarrierHardwareIsTerminalAndNeutral(t *testing.T) {
	var h meshCarrierHealth
	epoch := h.begin("radios", []string{"ble", "nan", "ethernet"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, carrier := range []string{"ble", "nan"} {
		attempts := 0
		runMeshCarrier(ctx, time.Millisecond, func(v localmesh.CarrierStatus) {
			h.report(epoch, carrier, v)
		}, func(context.Context, func(localmesh.CarrierStatus)) error {
			attempts++
			return fmt.Errorf("%w: no adapter", localmesh.ErrNoCarrierHardware)
		})
		if attempts != 1 {
			t.Fatalf("%s no-hardware result retried %d times", carrier, attempts)
		}
	}
	h.report(epoch, "ethernet", localmesh.CarrierStatus{NoHardware: true})
	state := h.status(services.LocalMeshRuntimeStatus{})
	if state.State != "unavailable" || state.Carriers["ble"] != "no hardware (no adapter)" {
		t.Fatalf("missing hardware shown as failure: %+v", state)
	}
	h.report(epoch, "ethernet", localmesh.CarrierStatus{Waiting: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "waiting" {
		t.Fatalf("waiting for Ethernet: %+v", state)
	}
	h.report(epoch, "ethernet", localmesh.CarrierStatus{Ready: true})
	if state := h.status(services.LocalMeshRuntimeStatus{}); state.State != "mesh-active" {
		t.Fatalf("missing radios degraded Ethernet: %+v", state)
	}
}

func TestNANWaitsForANewRadioAfterMissingHardware(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	radios := []string{}
	setRadios := func(names ...string) {
		mu.Lock()
		radios = names
		mu.Unlock()
	}
	current := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(radios)
	}
	runs := make(chan int, 4)
	statuses := make(chan localmesh.CarrierStatus, 8)
	done := make(chan error, 1)
	attempt := 0
	go func() {
		done <- retryOnNewRadio(ctx, current, time.Millisecond, func(v localmesh.CarrierStatus) { statuses <- v }, func(ctx context.Context, _ func(localmesh.CarrierStatus)) error {
			attempt++
			runs <- attempt
			if attempt == 1 {
				return fmt.Errorf("%w: no radio", localmesh.ErrNoCarrierHardware)
			}
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	if got := <-runs; got != 1 {
		t.Fatalf("first attempt = %d", got)
	}
	if v := <-statuses; !v.NoHardware || v.Detail != "no radio" {
		t.Fatalf("missing hardware was not reported: %+v", v)
	}
	select {
	case got := <-runs:
		t.Fatalf("retried attempt %d without a new radio", got)
	case <-time.After(50 * time.Millisecond):
	}
	setRadios("phy0")
	select {
	case got := <-runs:
		if got != 2 {
			t.Fatalf("second attempt = %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a new radio did not restart the carrier")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stop error = %v", err)
	}
}

func TestNANWaitForRadioStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	statuses := make(chan localmesh.CarrierStatus, 1)
	done := make(chan error, 1)
	go func() {
		done <- retryOnNewRadio(ctx, func() []string { return nil }, time.Millisecond, func(v localmesh.CarrierStatus) { statuses <- v }, func(context.Context, func(localmesh.CarrierStatus)) error {
			return localmesh.ErrNoCarrierHardware
		})
	}()
	if v := <-statuses; !v.NoHardware {
		t.Fatalf("missing hardware was not reported: %+v", v)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stop error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting for a radio ignored cancellation")
	}
}

func TestNANRunsAgainWhenARadioAppearedDuringTheAttempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	radios := []string{}
	current := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(radios)
	}
	runs := make(chan int, 4)
	attempt := 0
	go func() {
		_ = retryOnNewRadio(ctx, current, time.Hour, func(localmesh.CarrierStatus) {}, func(ctx context.Context, _ func(localmesh.CarrierStatus)) error {
			attempt++
			runs <- attempt
			if attempt == 1 {
				// The add-on loads while the helper is still deciding.
				mu.Lock()
				radios = []string{"phy0"}
				mu.Unlock()
				return localmesh.ErrNoCarrierHardware
			}
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-runs
	select {
	case got := <-runs:
		if got != 2 {
			t.Fatalf("second attempt = %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a radio that appeared during the attempt was missed")
	}
}

type delayedCarrierError struct{ error }

func (delayedCarrierError) CarrierRetryDelay() time.Duration { return time.Minute }

func TestCarrierRetryDelayAppliesOnlyToCurrentFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		attempt := 0
		runMeshCarrier(ctx, 5*time.Second, func(localmesh.CarrierStatus) {}, func(context.Context, func(localmesh.CarrierStatus)) error {
			attempt++
			switch attempt {
			case 1:
				return fmt.Errorf("wrapped: %w", delayedCarrierError{errors.New("unresponsive")})
			case 2:
				if elapsed := time.Since(start); elapsed != time.Minute {
					t.Fatalf("backoff %v", elapsed)
				}
				return errors.New("other failure")
			default:
				if elapsed := time.Since(start); elapsed != time.Minute+5*time.Second {
					t.Fatalf("normal retry %v", elapsed)
				}
				cancel()
				return nil
			}
		})
		if attempt != 3 {
			t.Fatalf("%d attempts", attempt)
		}
	})
}

func TestNANRetriesAfterLateSupplicantRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 3*interval)
		defer cancel()
		start := time.Now()
		attempts := 0
		radios := func() []string { return []string{"phy0", "phy1"} }
		err := retryOnNewRadio(ctx, radios, interval, func(s localmesh.CarrierStatus) {
			if !s.NoHardware || s.Err != nil {
				t.Fatalf("unexpected status while waiting: %+v", s)
			}
		}, func(context.Context, func(localmesh.CarrierStatus)) error {
			attempts++
			if elapsed := time.Since(start); elapsed != time.Duration(attempts-1)*interval {
				t.Fatalf("attempt %d at %s", attempts, elapsed)
			}
			// The old station lacks NAN. The add-on's PHY exists before
			// its station registers with the supplicant.
			if attempts < 3 {
				return localmesh.ErrNoCarrierHardware
			}
			return nil
		})
		if err != nil || attempts != 3 {
			t.Fatalf("attempts = %d, err = %v", attempts, err)
		}
	})
}
