package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/ble"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCheckNativeAppBuildCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake EIM executable uses a POSIX shell")
	}
	const activePython = "/active env/bin/python"
	const oldPython = "/old env/bin/python"
	for _, tc := range []struct {
		name, cache, configured, image    string
		simulator                         bool
		cacheIsDir, probeFails, wantProbe bool
		wantVersionError, wantPythonError bool
		wantError                         string
	}{
		{name: "fresh project"},
		{name: "cache without Python", cache: "Python3_EXECUTABLE:FILEPATH=" + oldPython},
		{name: "matching path", cache: "PYTHON:UNINITIALIZED=" + activePython + "\r\n", wantProbe: true},
		{name: "same IDF version after reinstall", cache: "PYTHON:UNINITIALIZED=" + oldPython, wantProbe: true, wantPythonError: true},
		{name: "different IDF version", cache: "PYTHON:UNINITIALIZED=" + oldPython, configured: "v6.1", wantVersionError: true},
		{name: "simulator Python path changed", simulator: true, cache: "PYTHON:UNINITIALIZED=" + oldPython, wantProbe: true, wantPythonError: true},
		{name: "simulator IDF version changed", simulator: true, cache: "PYTHON:UNINITIALIZED=" + oldPython, configured: "v6.1", wantVersionError: true},
		{name: "Docker skips EIM cache", cache: "PYTHON:UNINITIALIZED=" + oldPython, configured: "v6.1", image: "esp-idf:test"},
		{name: "cache read failed", cacheIsDir: true, wantError: "reading ESP-IDF build configuration"},
		{name: "Python probe failed", cache: "PYTHON:UNINITIALIZED=" + oldPython, probeFails: true, wantProbe: true, wantError: "checking its Python"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, bin := t.TempDir(), t.TempDir()
			buildRoot, wantBuildDir := project, ""
			if tc.simulator {
				var err error
				buildRoot, _, err = prepareSimulatorUART(project, "esp32s3", "", false)
				if err != nil {
					t.Fatal(err)
				}
				wantBuildDir = ".wendy-build/sim-uart/build"
			}
			build := filepath.Join(buildRoot, "build")
			if err := os.Mkdir(build, 0700); err != nil {
				t.Fatal(err)
			}
			const version = espidftoolchain.DefaultVersion
			configured := tc.configured
			if configured == "" {
				configured = version
			}
			if tc.cache != "" {
				description := fmt.Sprintf(`{"git_revision":%q}`, configured)
				if err := os.WriteFile(filepath.Join(build, "project_description.json"), []byte(description), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(build, "CMakeCache.txt"), []byte(tc.cache), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.cacheIsDir {
				if err := os.Mkdir(filepath.Join(build, "CMakeCache.txt"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			probeLog := filepath.Join(bin, "probe")
			t.Setenv("WENDY_TEST_PROBE_LOG", probeLog)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			script := "#!/bin/sh\nprintf '%s\\n' \"$3\" >> \"$WENDY_TEST_PROBE_LOG\"\n"
			if tc.probeFails {
				script += "exit 1\n"
			} else {
				script += "printf '%s\\n' WENDY_PYTHON '" + activePython + "' 3.13.18 /base/bin/python /esp-idf\n"
			}
			if err := os.WriteFile(filepath.Join(bin, "eim"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			toolchain := &espidftoolchain.ProjectToolchain{Image: tc.image}
			toolchain.UseIDF(version, true)
			err := checkNativeAppBuildCache(t.Context(), project, buildRoot, toolchain)
			var versionErr *IDFVersionChangedError
			var pythonErr *IDFPythonChangedError
			switch {
			case tc.wantVersionError:
				if !errors.As(err, &versionErr) || versionErr.Toolchain != toolchain || versionErr.BuildDir != wantBuildDir {
					t.Fatalf("expected an IDF version error for build dir %q with the selected toolchain, got %#v", wantBuildDir, err)
				}
			case tc.wantPythonError:
				if !errors.As(err, &pythonErr) || pythonErr.Toolchain != toolchain || pythonErr.BuildDir != wantBuildDir {
					t.Fatalf("expected a Python cache error for build dir %q with the selected toolchain, got %#v", wantBuildDir, err)
				}
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || errors.As(err, &pythonErr) {
					t.Fatalf("expected %q without requesting cleanup, got %v", tc.wantError, err)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
			}
			probe, err := os.ReadFile(probeLog)
			if tc.wantProbe && (err != nil || string(probe) != version+"\n") || !tc.wantProbe && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("EIM probe log = %q, %v, want probe = %t", probe, err, tc.wantProbe)
			}
		})
	}
}

func TestEspIdfBinaryPath(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		product string
		wantBin string // basename of the expected binary; "" means an error is expected
	}{
		{
			name: "binary named after CMake project name",
			files: map[string]string{
				"CMakeLists.txt": "cmake_minimum_required(VERSION 3.16)\ninclude($ENV{IDF_PATH}/tools/cmake/project.cmake)\nproject(myfw)\n",
				"build/myfw.bin": "firmware",
			},
			product: "my-folder",
			wantBin: "myfw.bin",
		},
		{
			name: "falls back to product without a project() declaration",
			files: map[string]string{
				"build/my-folder.bin": "firmware",
			},
			product: "my-folder",
			wantBin: "my-folder.bin",
		},
		{
			name: "missing binary",
			files: map[string]string{
				"CMakeLists.txt": "include($ENV{IDF_PATH}/tools/cmake/project.cmake)\nproject(myfw)\n",
			},
			product: "my-folder",
			wantBin: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			binPath, err := espIdfBinaryPath(dir, dir, tt.product)
			if tt.wantBin == "" {
				if err == nil {
					t.Fatal("espIdfBinaryPath() expected an error for a missing binary")
				}
				return
			}
			if err != nil {
				t.Fatalf("espIdfBinaryPath() error = %v", err)
			}
			if want := filepath.Join(dir, "build", tt.wantBin); binPath != want {
				t.Errorf("espIdfBinaryPath() = %q, want %q", binPath, want)
			}
		})
	}
}

func TestSerialExternalDeviceUnresponsive(t *testing.T) {
	p := &MicroWendyProvider{}
	dev := p.serialExternalDevice(discovery.SerialDevice{Port: "/dev/cu.usbmodem2101", Responsive: false})

	if dev.ConnectionInfo["needsInstall"] != "true" {
		t.Errorf("expected needsInstall=true for an unresponsive port, got ConnectionInfo=%+v", dev.ConnectionInfo)
	}
	if dev.ConnectionInfo["serialPort"] != "/dev/cu.usbmodem2101" {
		t.Errorf("expected serialPort to be preserved, got %+v", dev.ConnectionInfo)
	}
	if !dev.IsWendyDevice {
		t.Errorf("expected an unresponsive ESP32 board to still be flagged IsWendyDevice")
	}
}

// A board whose port another process holds is listed, but never as unflashed:
// offering to flash a working board would be wrong.
func TestSerialExternalDeviceBusy(t *testing.T) {
	p := &MicroWendyProvider{}
	dev := p.serialExternalDevice(discovery.SerialDevice{Port: "/dev/cu.usbmodem101", Busy: true})

	if dev.ConnectionInfo["needsInstall"] != "" {
		t.Errorf("a busy port must not be offered a firmware install, got ConnectionInfo=%+v", dev.ConnectionInfo)
	}
	if dev.ConnectionInfo["busy"] != "true" || dev.ConnectionInfo["serialPort"] != "/dev/cu.usbmodem101" || dev.ConnectionType() != "USB" {
		t.Errorf("expected a busy USB row carrying its port, got ConnectionInfo=%+v", dev.ConnectionInfo)
	}
	if !strings.Contains(dev.DisplayName, "in use") || !strings.Contains(dev.DisplayName, "/dev/cu.usbmodem101") {
		t.Errorf("DisplayName = %q, want it to say the port is in use", dev.DisplayName)
	}
}

func TestSerialExternalDeviceResponsive(t *testing.T) {
	p := &MicroWendyProvider{}
	dev := p.serialExternalDevice(discovery.SerialDevice{
		Port: "/dev/cu.usbmodem2101", Responsive: true,
		ID: "esp", Name: "esp", DisplayName: "esp",
		EnrolledDeviceID: "0b8e3a52-6f1d-4c8e-9a47-2d5f1e6c7b90",
		TenantID:         "11111111-1111-4111-8111-111111111111",
	})

	if dev.ConnectionInfo["needsInstall"] != "" {
		t.Errorf("expected no needsInstall marker for a responsive port, got ConnectionInfo=%+v", dev.ConnectionInfo)
	}
	if dev.DisplayName != "esp" {
		t.Errorf("expected the resolved identity display name to be used, got %q", dev.DisplayName)
	}
	// The hardware id stays deviceId; the enrolled UUID rides alongside so the
	// row dedups with the board's LAN and BLE rows.
	if dev.ConnectionInfo["deviceId"] != "esp" {
		t.Errorf("deviceId = %q, want the hardware id %q", dev.ConnectionInfo["deviceId"], "esp")
	}
	if dev.ConnectionInfo["tenantId"] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("lost enrollment tenant: %+v", dev.ConnectionInfo)
	}
	if got, want := dev.ConnectionInfo["enrolledDeviceId"], "0b8e3a52-6f1d-4c8e-9a47-2d5f1e6c7b90"; got != want {
		t.Errorf("enrolledDeviceId = %q, want %q", got, want)
	}
}

func TestConnectableLiteMDNSService(t *testing.T) {
	tests := []struct {
		name string
		svc  discovery.MDNSService
		want bool
	}{
		{name: "resolved", svc: discovery.MDNSService{IPAddress: "192.0.2.10", Port: 5054}, want: true},
		{name: "stale record without address", svc: discovery.MDNSService{Hostname: "old.local", Port: 5054}, want: false},
		{name: "missing port", svc: discovery.MDNSService{IPAddress: "192.0.2.10"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := connectableLiteMDNSService(tt.svc); got != tt.want {
				t.Errorf("connectableLiteMDNSService(%+v) = %v, want %v", tt.svc, got, tt.want)
			}
		})
	}
}

func TestContendedPortsError(t *testing.T) {
	tests := []struct {
		name  string
		ports []string
		want  string
	}{
		{
			name:  "single port",
			ports: []string{"/dev/cu.usbmodem101"},
			want:  "found an ESP32 serial port but couldn't open it: /dev/cu.usbmodem101 is in use by another process (e.g. a running `wendy device camera view` or `wendy run`) — stop it and try again",
		},
		{
			name:  "multiple ports",
			ports: []string{"/dev/cu.usbmodem101", "/dev/cu.usbmodem201"},
			want:  "found 2 ESP32 serial ports but couldn't open them: /dev/cu.usbmodem101, /dev/cu.usbmodem201 are in use by another process (e.g. a running `wendy device camera view` or `wendy run`) — stop it and try again",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contendedPortsError(tt.ports).Error(); got != tt.want {
				t.Errorf("contendedPortsError(%v) = %q, want %q", tt.ports, got, tt.want)
			}
		})
	}
}

func TestConnectSerialWithRetrySucceedsAfterTransientFailures(t *testing.T) {
	origFn, origDelay := connectSerialFn, serialConnectRetryDelay
	defer func() { connectSerialFn, serialConnectRetryDelay = origFn, origDelay }()
	serialConnectRetryDelay = time.Millisecond

	var attempts int
	connectSerialFn = func(_ context.Context, _ *liteclient.WendyLiteClient, _ string) error {
		attempts++
		if attempts < serialConnectMaxAttempts {
			return errors.New("reading header: read timeout")
		}
		return nil
	}

	if err := connectSerialWithRetry(context.Background(), nil, "/dev/cu.usbmodem2101"); err != nil {
		t.Fatalf("connectSerialWithRetry() error = %v, want nil after eventual success", err)
	}
	if attempts != serialConnectMaxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, serialConnectMaxAttempts)
	}
}

func TestSerialReservationTimeoutIsReportedOnce(t *testing.T) {
	previous := connectSerialFn
	t.Cleanup(func() { connectSerialFn = previous })
	attempts := 0
	connectSerialFn = func(context.Context, *liteclient.WendyLiteClient, string) error {
		attempts++
		return errors.Join(liteclient.ErrSerialPortUnavailable, serialsession.ErrBusy)
	}
	if err := connectSerialWithRetry(t.Context(), nil, "test"); !errors.Is(err, serialsession.ErrBusy) || attempts != 1 {
		t.Fatalf("busy board: error %v after %d attempts", err, attempts)
	}
}

func TestReplacedBoardIsNotRetriedOnAClosedClient(t *testing.T) {
	previous := connectSerialFn
	t.Cleanup(func() { connectSerialFn = previous })
	attempts := 0
	connectSerialFn = func(context.Context, *liteclient.WendyLiteClient, string) error {
		attempts++
		return fmt.Errorf("%w: %w while connecting", liteclient.ErrSerialPortUnavailable, liteclient.ErrSelectedBoardChanged)
	}
	if err := connectSerialWithRetry(t.Context(), nil, "test"); !errors.Is(err, liteclient.ErrSelectedBoardChanged) || attempts != 1 {
		t.Fatalf("replaced board: error %v after %d attempts", err, attempts)
	}
}

func TestConnectSerialWithRetryGivesUpAfterMaxAttempts(t *testing.T) {
	origFn, origDelay := connectSerialFn, serialConnectRetryDelay
	defer func() { connectSerialFn, serialConnectRetryDelay = origFn, origDelay }()
	serialConnectRetryDelay = time.Millisecond

	wantErr := errors.New("reading header: read timeout")
	var attempts int
	connectSerialFn = func(_ context.Context, _ *liteclient.WendyLiteClient, _ string) error {
		attempts++
		return wantErr
	}

	err := connectSerialWithRetry(context.Background(), nil, "/dev/cu.usbmodem2101")
	if !errors.Is(err, wantErr) {
		t.Fatalf("connectSerialWithRetry() error = %v, want it to wrap %v", err, wantErr)
	}
	if attempts != serialConnectMaxAttempts {
		t.Errorf("attempts = %d, want %d", attempts, serialConnectMaxAttempts)
	}
	if !strings.Contains(err.Error(), "/dev/cu.usbmodem2101") {
		t.Errorf("error %q should mention the serial port", err.Error())
	}
}

func TestGetDeviceInfoShortCircuitsForNeedsInstall(t *testing.T) {
	p := &MicroWendyProvider{}
	device := p.serialExternalDevice(discovery.SerialDevice{Port: "/dev/cu.usbmodem2101", Responsive: false})

	_, err := p.GetDeviceInfo(context.Background(), device)

	var unsupported *AppRequirementsUnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("GetDeviceInfo() error = %v, want an *AppRequirementsUnsupportedError", err)
	}
}

func TestBLEExternalDevice(t *testing.T) {
	p := &MicroWendyProvider{}
	dev := p.bleExternalDevice(discovery.BLELiteDevice{
		Address: "1B2C3D4E-0000-0000-0000-000000000000",
		Name:    "wendy-5f2c",
		RSSI:    -42,
		Info: ble.LiteInfo{
			PSM: 129, DeviceID: "5f2c", DeviceName: "wendy-5f2c",
			DisplayName: "Kitchen Sensor", MTLSEnabled: true,
		},
	})

	if dev.ID != "wendy-lite:1B2C3D4E-0000-0000-0000-000000000000" {
		t.Errorf("expected the BLE address to identify the connection, got ID %q", dev.ID)
	}
	if dev.DisplayName != "Kitchen Sensor" {
		t.Errorf("expected the device's display name, got %q", dev.DisplayName)
	}
	if dev.ConnectionType() != "BLE" {
		t.Errorf("expected connection type BLE, got %q", dev.ConnectionType())
	}
	if dev.ConnectionInfo["address"] != "1B2C3D4E-0000-0000-0000-000000000000" {
		t.Errorf("expected the address to be preserved, got ConnectionInfo=%+v", dev.ConnectionInfo)
	}
	if dev.ConnectionInfo["psm"] != "129" {
		t.Errorf("expected the published PSM to travel with the row, got %q", dev.ConnectionInfo["psm"])
	}
	if dev.ConnectionInfo["mtls"] != "true" {
		t.Errorf("expected mtls=true for a device that reported it, got %q", dev.ConnectionInfo["mtls"])
	}
	if !dev.IsWendyDevice {
		t.Error("expected a Wendy Lite board to be flagged IsWendyDevice")
	}
}

func TestBLELiteDisplayName(t *testing.T) {
	tests := []struct {
		name string
		dev  discovery.BLELiteDevice
		want string
	}{
		{
			name: "display name wins",
			dev:  discovery.BLELiteDevice{Name: "adv", Info: ble.LiteInfo{DeviceName: "device", DisplayName: "display"}},
			want: "display",
		},
		{
			name: "falls back to the device name",
			dev:  discovery.BLELiteDevice{Name: "adv", Info: ble.LiteInfo{DeviceName: "device"}},
			want: "device",
		},
		{
			name: "falls back to the advertised name",
			dev:  discovery.BLELiteDevice{Name: "adv"},
			want: "adv",
		},
		{
			name: "generic label when the board named itself nothing",
			dev:  discovery.BLELiteDevice{Address: "aa:bb"},
			want: "Wendy Lite",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bleLiteDisplayName(tt.dev); got != tt.want {
				t.Errorf("bleLiteDisplayName(%+v) = %q, want %q", tt.dev, got, tt.want)
			}
		})
	}
}

// collectExternalDevices runs streamDevices over the given sources and returns
// its last emission — every snapshot is the whole set, so the final one is the
// state the stream ended on. The caller ends the stream by cancelling ctx
// (streamDevices no longer returns just because one source's channel closes —
// see TestStreamDevicesSurvivesMDNSStreamEnding).
func collectExternalDevices(
	ctx context.Context,
	svcCh <-chan discovery.MDNSService,
	serialUpdates <-chan []discovery.SerialDevice,
	bleCh <-chan []discovery.BLELiteDevice,
) []models.ExternalDevice {
	out := make(chan []models.ExternalDevice, 16)
	go func() {
		defer close(out)
		(&MicroWendyProvider{}).streamDevices(ctx, svcCh, serialUpdates, bleCh, nil, out)
	}()

	var devices []models.ExternalDevice
	for snapshot := range out {
		devices = snapshot
	}
	return devices
}

func TestStreamDevicesEmitsBLEDevices(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bleCh := make(chan []discovery.BLELiteDevice, 1)
	bleCh <- []discovery.BLELiteDevice{
		{Address: "aa", Info: ble.LiteInfo{PSM: 128, DisplayName: "one", MTLSEnabled: true}},
		{Address: "bb", Info: ble.LiteInfo{PSM: 128, DisplayName: "two", MTLSEnabled: true}},
	}
	close(bleCh)

	svcCh := make(chan discovery.MDNSService)
	go func() {
		// Give the BLE snapshot above time to be drained before ending the
		// stream.
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	devices := collectExternalDevices(ctx, svcCh, nil, bleCh)
	if len(devices) != 2 {
		t.Fatalf("got %d devices, want both BLE boards: %+v", len(devices), devices)
	}
	for _, dev := range devices {
		if dev.ConnectionType() != "BLE" {
			t.Errorf("expected BLE rows, got %+v", dev)
		}
	}
}

func TestStreamDevicesSurvivesBLEStreamEnding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bleCh := make(chan []discovery.BLELiteDevice)
	close(bleCh)

	svcCh := make(chan discovery.MDNSService, 1)
	svcCh <- discovery.MDNSService{Hostname: "lite.local", IPAddress: "192.0.2.10", Port: 5054}
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	devices := collectExternalDevices(ctx, svcCh, nil, bleCh)
	if len(devices) != 1 || devices[0].ConnectionType() != "LAN" {
		t.Fatalf("a closed BLE stream must not stop mDNS discovery; got %+v", devices)
	}
}

// TestStreamDevicesSurvivesMDNSStreamEnding is the regression test for the
// mirror-image bug: streamDevices used to treat the mDNS browse closing as a
// reason to end the whole merge, which stopped draining bleCh — against the
// real sources, that left startBLELiteSource's forwarder permanently blocked
// on an unbuffered send (see startBLELiteSource), keeping BLE scan goroutines
// and the radio alive for no reason. Against these plain channels, the same
// bug deadlocks this test: the goroutine below would block forever sending to
// bleCh once svcCh has already ended the stream.
func TestStreamDevicesSurvivesMDNSStreamEnding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svcCh := make(chan discovery.MDNSService)
	close(svcCh) // mDNS browse died immediately; ctx stays live.

	bleCh := make(chan []discovery.BLELiteDevice)
	out := make(chan []models.ExternalDevice, 16)
	go func() {
		defer close(out)
		(&MicroWendyProvider{}).streamDevices(ctx, svcCh, nil, bleCh, nil, out)
	}()

	// Sent after svcCh has already closed, so this only succeeds if the merge
	// loop is still running (and still reading bleCh) rather than having
	// returned when mDNS died. If that regression comes back this send blocks
	// forever and the test times out, which is the failure we want.
	bleCh <- []discovery.BLELiteDevice{
		{Address: "aa", Info: ble.LiteInfo{PSM: 128, DisplayName: "one", MTLSEnabled: true}},
	}

	// Take the snapshot before cancelling, rather than cancelling straight
	// after the send. emit() selects between sending to out and ctx.Done(), so
	// once the context is already cancelled both cases are ready — out has room
	// — and Go picks at random, dropping the snapshot often enough to fail this
	// test roughly 3% of the time under -race.
	devices := <-out
	cancel()
	for range out { //nolint:revive // drain so streamDevices' goroutine can exit
	}

	if len(devices) != 1 || devices[0].ConnectionType() != "BLE" {
		t.Fatalf("a closed mDNS browse must not stop BLE discovery; got %+v", devices)
	}
}

// TestStreamDevicesSnapshotMirrorsEachSource pins the ContinuousDiscoverer
// contract: an emission is the union of the sources, and each source's shape
// is respected — the newest serial set replaces the previous one (so an
// unplugged board drops out) while mDNS rows, which only ever arrive as
// announcements, stay.
func TestStreamDevicesSnapshotMirrorsEachSource(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Unbuffered, so each send lands before the next one is attempted and the
	// sequence below is the order streamDevices sees.
	svcCh := make(chan discovery.MDNSService)
	serialUpdates := make(chan []discovery.SerialDevice)

	go func() {
		serialUpdates <- []discovery.SerialDevice{
			{Port: "/dev/ttyUSB0", ID: "board", Name: "board", DisplayName: "Board", Responsive: true},
		}
		svcCh <- discovery.MDNSService{Hostname: "lite.local", IPAddress: "192.0.2.10", Port: 5054}
		// The board is unplugged: the scanner now reports an empty set.
		serialUpdates <- nil
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	devices := collectExternalDevices(ctx, svcCh, serialUpdates, nil)
	if len(devices) != 1 || devices[0].ConnectionType() != "LAN" {
		t.Fatalf("the unplugged board must drop out and the mDNS row must stay; got %+v", devices)
	}
}

// TestStreamDevicesDeduplicatesRepeatedMDNSService proves a re-announced
// service updates its row in place instead of appending a second one — a
// browse re-sends records freely, and every snapshot is consumed as-is.
func TestStreamDevicesDeduplicatesRepeatedMDNSService(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svcCh := make(chan discovery.MDNSService, 2)
	svc := discovery.MDNSService{Hostname: "lite.local", IPAddress: "192.0.2.10", Port: 5054}
	svcCh <- svc
	svcCh <- svc
	go func() {
		// Give both buffered sends time to be drained before ending the
		// stream.
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	devices := collectExternalDevices(ctx, svcCh, nil, nil)
	if len(devices) != 1 {
		t.Fatalf("a re-announced service must not duplicate its row; got %+v", devices)
	}
}

func TestConnectClientRejectsBLEWithoutAddress(t *testing.T) {
	p := &MicroWendyProvider{}
	_, err := p.connectClient(context.Background(), models.ExternalDevice{
		ConnectionInfo: map[string]string{"type": "BLE"},
	})
	if err == nil || !strings.Contains(err.Error(), "missing BLE address") {
		t.Errorf("expected a missing-address error, got %v", err)
	}
}

// setCloudRelayDialer swaps the Cloud hook for one test.
func setCloudRelayDialer(t *testing.T, dial func(context.Context, models.ExternalDevice) (*grpc.ClientConn, context.Context, error)) {
	t.Helper()
	old := CloudRelayDialer
	if dial == nil {
		CloudRelayDialer = nil
	} else {
		CloudRelayDialer = func(ctx context.Context, device models.ExternalDevice, _ bool) (*grpc.ClientConn, context.Context, liteclient.RelayOptions, error) {
			conn, callCtx, err := dial(ctx, device)
			return conn, callCtx, liteclient.RelayOptions{}, err
		}
	}
	t.Cleanup(func() { CloudRelayDialer = old })
}

func TestConnectClientRejectsCloudWithoutAssetID(t *testing.T) {
	setCloudRelayDialer(t, func(context.Context, models.ExternalDevice) (*grpc.ClientConn, context.Context, error) {
		t.Error("dialled Wendy Cloud for a device without an asset ID")
		return nil, nil, errors.New("unreachable")
	})
	p := &MicroWendyProvider{}
	_, err := p.connectClient(context.Background(), models.ExternalDevice{
		ConnectionInfo: map[string]string{"type": "Cloud"},
	})
	if err == nil || !strings.Contains(err.Error(), "missing Cloud asset ID") {
		t.Errorf("expected a missing-asset error, got %v", err)
	}
}

func TestConnectClientRejectsCloudWithoutDialer(t *testing.T) {
	setCloudRelayDialer(t, nil)
	p := &MicroWendyProvider{}
	_, err := p.connectClient(context.Background(), models.ExternalDevice{
		ConnectionInfo: map[string]string{"type": "Cloud", "assetId": "0b6f7a52-5d1e-4c3b-9a8e-2f4d6c8b1a3e"},
	})
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Errorf("expected an unavailable-Cloud error, got %v", err)
	}
}

func TestConnectClientReportsCloudDialError(t *testing.T) {
	failure := errors.New("no login for this tenant")
	var dialled models.ExternalDevice
	setCloudRelayDialer(t, func(_ context.Context, device models.ExternalDevice) (*grpc.ClientConn, context.Context, error) {
		dialled = device
		return nil, nil, failure
	})
	p := &MicroWendyProvider{}
	device := models.ExternalDevice{
		ConnectionInfo: map[string]string{"type": "Cloud", "assetId": "0b6f7a52-5d1e-4c3b-9a8e-2f4d6c8b1a3e"},
	}
	_, err := p.connectClient(context.Background(), device)
	if !errors.Is(err, failure) {
		t.Fatalf("expected the dial error, got %v", err)
	}
	if dialled.ConnectionInfo["assetId"] != device.ConnectionInfo["assetId"] {
		t.Errorf("dialer got %+v, want the selected device", dialled)
	}
}

func TestConnectClientRenewsLiteLeafOnceWhenCloudRefusesIt(t *testing.T) {
	for message, want := range map[string][]bool{
		"invalid Lite principal request": {false, true},
		"missing tunnel:connect":         {false},
	} {
		var renews []bool
		old := CloudRelayDialer
		t.Cleanup(func() { CloudRelayDialer = old })
		CloudRelayDialer = func(_ context.Context, _ models.ExternalDevice, renew bool) (*grpc.ClientConn, context.Context, liteclient.RelayOptions, error) {
			renews = append(renews, renew)
			return nil, nil, liteclient.RelayOptions{}, status.Error(codes.PermissionDenied, message)
		}
		p := &MicroWendyProvider{}
		_, err := p.connectClient(context.Background(), models.ExternalDevice{
			ConnectionInfo: map[string]string{"type": "Cloud", "assetId": "0b6f7a52-5d1e-4c3b-9a8e-2f4d6c8b1a3e"},
		})
		if status.Code(err) != codes.PermissionDenied || !slices.Equal(renews, want) {
			t.Errorf("%q: renews = %v, err = %v; want %v", message, renews, err, want)
		}
	}
}

func TestLiteProjectBoardRefresh(t *testing.T) {
	const profile = `{"board":"seeed_xiao"}`
	for _, tc := range []struct {
		device, file string
		refresh      bool
	}{
		{"seeed_xiao", "", true},
		{"seeed_xiao", "custom", true},
		{"seeed_xiao", "seeed_xiao", false},
		{"", "", false},
		{"", "seeed_xiao", false},
	} {
		t.Run(tc.device+"/"+tc.file, func(t *testing.T) {
			dir := t.TempDir()
			data := "CONFIG_WENDY_VERSION=\"0.16.0\"\nCONFIG_WENDY_BUILD_PROFILE=\"{\\\"board\\\":\\\"seeed_xiao\\\"}\"\n"
			if tc.file != "" {
				data += fmt.Sprintf("CONFIG_WENDY_BOARD=%q\n", tc.file)
			}
			if err := os.WriteFile(filepath.Join(dir, "sdkconfig.defaults.wendy"), []byte(data), 0644); err != nil {
				t.Fatal(err)
			}
			di := &ProviderDeviceInfo{Board: tc.device, LiteVersion: "0.16.0", LiteBuildProfile: profile}
			err := checkLiteProjectSetup(dir, di, "esp32s3")
			var repair *LiteAppDefaultsError
			if errors.As(err, &repair) != tc.refresh {
				t.Fatalf("want defaults refresh %v, got %v", tc.refresh, err)
			}
		})
	}
}
