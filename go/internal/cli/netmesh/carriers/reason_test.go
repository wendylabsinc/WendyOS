package carriers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/ble/scan"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func TestBluetoothReasons(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{scan.PermissionDenied, "bluetooth_permission_denied"},
		{scan.Restricted, "bluetooth_restricted"},
		{scan.PoweredOff, "bluetooth_powered_off"},
		{scan.NoAdapter, "bluetooth_no_adapter"},
		{scan.Unsupported, "bluetooth_unsupported"},
		{scan.CheckFailed, "bluetooth_check_failed"},
		{context.DeadlineExceeded, "bluetooth_startup_timeout"},
		{scan.DiscoveryStopped, "bluetooth_scan_stopped"},
		{errors.New("permission denied"), "bluetooth_scan_failed"},
	} {
		err := fmt.Errorf("private device path: %w", tc.err)
		reason := UnavailableReason(BLE, err)
		if reason != tc.want || ReasonDetail(reason) == "" || strings.Contains(ReasonDetail(reason), "private") {
			t.Fatalf("%v: got %s", tc.err, reason)
		}
	}
	if ReasonDetail("unsafe input") != "" {
		t.Fatal("unknown diagnostic rendered")
	}
}

func TestDeniedBLEPreflightReportsUnavailableBeforeInitialScan(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := bluetoothSource(meshid.Device{}, func(context.Context) error { return scan.PermissionDenied })
	cfg := testConfig(func(context.Context, Candidate) error { return nil }, NamedSource(BLE, source))
	result := make(chan string, 2)
	cfg.SourceReady = func(name string, available func() bool, err error) {
		if available != nil {
			t.Error("denied preflight marked ready")
		}
		result <- UnavailableReason(name, err)
	}
	cfg.InitialScanComplete = func(bool) { result <- "done"; cancel() }
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()
	if wait(t, result) != "bluetooth_permission_denied" || wait(t, result) != "done" {
		t.Fatal("preflight failure missing at publication")
	}
	if err := wait(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
