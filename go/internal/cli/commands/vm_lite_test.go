package commands

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/litebuild"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	wendymcp "github.com/wendylabsinc/wendy/go/internal/cli/mcp"
	"github.com/wendylabsinc/wendy/go/internal/cli/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

func liteTestImage() []byte {
	b := bytes.Repeat([]byte{0xff}, 0x10000)
	b[0] = 0xe9
	binary.LittleEndian.PutUint16(b[12:14], 13)
	p := b[espPartTableOffset : espPartTableOffset+espPartEntrySize]
	clear(p)
	binary.LittleEndian.PutUint16(p, espPartMagic)
	p[2] = 1
	binary.LittleEndian.PutUint32(p[4:], 0xf000)
	binary.LittleEndian.PutUint32(p[8:], 0x1000)
	copy(p[12:], "wendy_conf")
	return b
}

// liteTestNativeImage is liteTestImage with the OTA partitions of native
// firmware.
func liteTestNativeImage() []byte {
	b := liteTestImage()
	for i, part := range []struct {
		name         string
		typ, subtype byte
		offset, size uint32
	}{
		{"otadata", 1, 0, 0xd000, 0x2000},
		{"ota_0", 0, 0x10, 0x10000, 0x1000},
		{"ota_1", 0, 0x11, 0x11000, 0x1000},
	} {
		p := b[espPartTableOffset+(i+1)*espPartEntrySize : espPartTableOffset+(i+2)*espPartEntrySize]
		clear(p)
		binary.LittleEndian.PutUint16(p, espPartMagic)
		p[2], p[3] = part.typ, part.subtype
		binary.LittleEndian.PutUint32(p[4:], part.offset)
		binary.LittleEndian.PutUint32(p[8:], part.size)
		copy(p[12:], part.name)
	}
	return b
}

// stubLiteSimulatorBuild replaces the Wendy Lite build: it records the
// options and returns image.
func stubLiteSimulatorBuild(t *testing.T, image []byte) *[]liteBuildOptions {
	t.Helper()
	var calls []liteBuildOptions
	previous := buildLiteFirmwareFn
	t.Cleanup(func() { buildLiteFirmwareFn = previous })
	buildLiteFirmwareFn = func(_ context.Context, o liteBuildOptions) (*liteFirmware, error) {
		calls = append(calls, o)
		src := litebuild.Source{Name: "feature/x", Version: strings.Repeat("ab", 20), Commit: strings.Repeat("ab", 20)}
		return &liteFirmware{img: NewEspFlashImage(bytes.Clone(image)), src: src}, nil
	}
	return &calls
}

func TestLiteSimulatorBuildsFirmware(t *testing.T) {
	for _, tc := range []struct {
		profile string
		image   []byte
	}{
		{vm.ProfileWendyLite, liteTestImage()},
		{vm.ProfileWendyLiteNative, liteTestNativeImage()},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			calls := stubLiteSimulatorBuild(t, tc.image)
			store := &vm.Store{Root: t.TempDir()}
			info, err := createLiteSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "lite", Profile: tc.profile, FromSource: true, Version: "feature/x"})
			if err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 {
				t.Fatalf("%d builds, want 1", len(*calls))
			}
			o := (*calls)[0]
			// The values of the profile come from the master configuration
			// of the version that is built (liteSimulatorGiven).
			if len(o.attrs) != 0 || o.simulator != tc.profile || o.version != "feature/x" || o.nightly {
				t.Fatalf("build options: attrs %v, simulator %q, version %q, nightly %v", o.attrs, o.simulator, o.version, o.nightly)
			}
			// stdout is the JSON-RPC channel of the MCP server.
			if o.out != os.Stderr {
				t.Fatal("the build output does not go to stderr")
			}
			if !strings.Contains(o.versionHint, "wendy vm create lite --profile "+tc.profile+" --from-source --version") {
				t.Fatalf("version hint: %q", o.versionHint)
			}
			if info.Profile != tc.profile || info.Version != strings.Repeat("ab", 20) || info.Source != "build" || info.State != "stopped" {
				t.Fatalf("unexpected simulator: %+v", info)
			}
			disk, err := os.ReadFile(store.DiskPath("lite"))
			if err != nil {
				t.Fatal(err)
			}
			if string(disk[0xf000:0xf004]) != "WYC0" {
				t.Fatal("the simulator configuration is not written")
			}

			// A taken name fails before the build.
			if _, err := createLiteSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "lite", Profile: tc.profile, Nightly: true}); err == nil {
				t.Fatal("duplicate accepted")
			}
			if len(*calls) != 1 {
				t.Fatal("a taken name was built")
			}
		})
	}
}

func TestLiteSimulatorBuildChecks(t *testing.T) {
	calls := stubLiteSimulatorBuild(t, liteTestImage())
	store := &vm.Store{Root: t.TempDir()}

	// A WASM build has no OTA slots: the native profile refuses it.
	_, err := createLiteSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "native", Profile: vm.ProfileWendyLiteNative, FromSource: true, Nightly: true})
	if err == nil || !strings.Contains(err.Error(), "OTA slots") {
		t.Fatalf("got %v", err)
	}
	if len(*calls) != 1 || !(*calls)[0].nightly {
		t.Fatalf("builds: %+v", *calls)
	}
	if _, err := os.Stat(store.Dir("native")); !os.IsNotExist(err) {
		t.Fatal("incompatible firmware created a simulator")
	}

	path := t.TempDir() + "/firmware.bin"
	if err := os.WriteFile(path, liteTestImage(), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []wendymcp.SimulatorCreateOptions{
		{Name: "lite", Image: path, Nightly: true},
		{Name: "lite", Image: path, Version: "1.0.0"},
		{Name: "lite", Nightly: true, Version: "1.0.0"},
	} {
		if _, err := createLiteSimulator(context.Background(), store, opts); err == nil {
			t.Errorf("%+v accepted", opts)
		}
	}
	if len(*calls) != 1 {
		t.Fatal("refused options were built")
	}
}

// liteSimulatorConf is a master configuration with the attributes and the
// simulator profiles of the real one. Each attribute changes the sdkconfig,
// as in the real one: an attribute that changes nothing is never asked, and
// a value given for it is not possible.
const liteSimulatorConf = `
attributes:
  board: {type: string, enum: [custom, esp32c6_devkit_c_1_n8]}
  chip: {type: string, enum: [esp32c6, esp32s3]}
  idf_version: {type: string, enum: ["6.0.3"]}
  idf_preview: {type: boolean}
  flash_size: {type: size, enum: [4MiB, 8MiB]}
  app_type: {type: string, enum: [native, wasm]}
  sensor_link_av: {type: boolean}
  wendy_net: {type: boolean}
  cloud_tunnel: {type: boolean}
  chain_algorithm: {type: string, enum: [ecdsa_p256, ml_dsa]}
rules:
  - if: board == "custom"
    set: {wendy_net: false}
  - if: board == "esp32c6_devkit_c_1_n8"
    set: {chip: esp32c6, flash_size: 8MiB}
    sdkconfig: CONFIG_DEVKIT=y
  - set: {idf_version: "6.0.3", idf_preview: false}
  - if: chip == "esp32c6"
    sdkconfig: CONFIG_C6=y
  - if: flash_size == 8MiB
    sdkconfig: CONFIG_8MB=y
  - if: app_type == "native"
    sdkconfig: CONFIG_NATIVE=y
  - if: sensor_link_av
    sdkconfig: CONFIG_AV=y
  - if: wendy_net
    sdkconfig: CONFIG_NET=y
  - if: cloud_tunnel
    sdkconfig: CONFIG_TUNNEL=y
  - if: chain_algorithm == "ml_dsa"
    sdkconfig: CONFIG_MLDSA=y
  - if: chain_algorithm == "ml_dsa" && chip == "esp32c6"
    warn: {id: w1, message: The ESP32-C6 has no PSRAM for ML-DSA.}
display:
  board: {priority: 1}
  chip: {priority: 2}
  flash_size: {priority: 3}
  sensor_link_av: {priority: 4}
  app_type: {priority: 5}
  wendy_net: {priority: 6}
  cloud_tunnel: {priority: 7}
  chain_algorithm: {priority: 8}
simulator:
  wendy-lite:
    board: custom
    chip: esp32c6
    flash_size: 8MiB
    app_type: wasm
    sensor_link_av: false
    wendy_net: false
    cloud_tunnel: false
    chain_algorithm: ecdsa_p256
  wendy-lite-native:
    board: custom
    chip: esp32c6
    flash_size: 8MiB
    app_type: native
    sensor_link_av: false
    wendy_net: false
    cloud_tunnel: false
    chain_algorithm: ecdsa_p256
`

func TestLiteSimulatorBuildValues(t *testing.T) {
	src := litebuild.Source{Name: "1.2.3", Version: "1.2.3", Commit: strings.Repeat("cd", 20)}
	run := func(conf, profile string) (*litebuild.Model, *litebuild.Result, error) {
		t.Helper()
		m, err := litebuild.Load([]byte(conf), "test")
		if err != nil {
			t.Fatal(err)
		}
		c, err := litebuild.NewConfigurator(m, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.Given, err = liteSimulatorGiven(m, src, profile)
		if err != nil {
			return m, nil, err
		}
		res, err := c.Run(&liteSimulatorPrompter{TUIPrompter: litebuild.TUIPrompter{Out: io.Discard}, src: src, profile: profile})
		return m, res, err
	}

	// Each profile of the CLI answers every question, with its values from
	// the master configuration.
	for profile, appType := range map[string]string{vm.ProfileWendyLite: "wasm", vm.ProfileWendyLiteNative: "native"} {
		m, res, err := run(liteSimulatorConf, profile)
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		b, err := liteBuildSteps(m, res)
		if err != nil || b.chip != vm.LiteChip {
			t.Fatalf("%s: build: %+v, %v", profile, b, err)
		}
		if err := checkLiteSimulatorChip(src, profile, b.chip); err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		// wendy_net=false is a value of the profile, but the custom board
		// rule sets it: it is not an input.
		want := []string{"board=custom", "chip=esp32c6", "flash_size=8MiB", "app_type=" + appType,
			"sensor_link_av=false", "cloud_tunnel=false", "chain_algorithm=ecdsa_p256"}
		if !slices.Equal(b.configure, want) {
			t.Fatalf("%s: configure.py arguments %v, want %v", profile, b.configure, want)
		}
		if len(res.Solution.Warnings) != 0 {
			t.Errorf("%s: the profile gives warning %s", profile, res.Solution.Warnings[0].Warning.ID)
		}
	}

	// A question that the profile does not answer.
	noCustomRule := strings.Replace(liteSimulatorConf, "  - if: board == \"custom\"\n    set: {wendy_net: false}\n", "", 1)
	noCustomRule = strings.ReplaceAll(noCustomRule, "    wendy_net: false\n", "")
	_, _, err := run(noCustomRule, vm.ProfileWendyLiteNative)
	if err == nil || !strings.Contains(err.Error(), "(wendy_net), which the wendy-lite-native simulator does not set") {
		t.Fatalf("got %v", err)
	}

	// A Wendy Lite version without the profile.
	_, _, err = run(strings.Replace(liteSimulatorConf, "  wendy-lite-native:\n", "  wendy-lite-other:\n", 1), vm.ProfileWendyLiteNative)
	if err == nil || !strings.HasPrefix(err.Error(), "Wendy Lite 1.2.3 cannot be built for the wendy-lite-native simulator: ") ||
		!strings.Contains(err.Error(), `master_config.yaml has no simulator profile "wendy-lite-native"`) {
		t.Fatalf("got %v", err)
	}

	// A profile for a chip that esp-emu does not emulate.
	err = checkLiteSimulatorChip(src, vm.ProfileWendyLiteNative, "esp32s3")
	if err == nil || !strings.Contains(err.Error(), "the profile gives chip esp32s3, but the simulator emulates an esp32c6") {
		t.Fatalf("got %v", err)
	}
}

func TestLiteFlashPrivateConfiguration(t *testing.T) {
	input := liteTestImage()
	original := bytes.Clone(input)
	b, err := prepareLiteFlash("test-lite", input)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(input, original) {
		t.Fatal("source firmware changed")
	}
	if !bytes.Equal(b[:0xf000], original[:0xf000]) {
		t.Fatal("firmware outside config changed")
	}
	if string(b[0xf000:0xf004]) != "WYC0" {
		t.Fatal("missing config header")
	}
	var conf litepb.WendyConf
	n := binary.LittleEndian.Uint32(b[0xf004:0xf008])
	if err := proto.Unmarshal(b[0xf008:0xf008+n], &conf); err != nil {
		t.Fatal(err)
	}
	if conf.GetDeviceName() != "test-lite" || conf.GetWifi().GetNetworks()[0].GetSsid() != vm.LiteSSID || conf.Provisioning != nil {
		t.Fatalf("unexpected config: %v", &conf)
	}
	for _, mutate := range []func([]byte){
		func(b []byte) { b[0] = 0 },
		func(b []byte) { b[12] = 9 },
		func(b []byte) { binary.LittleEndian.PutUint32(b[espPartTableOffset+4:], 0xfffffff0) },
	} {
		bad := bytes.Clone(input)
		mutate(bad)
		if _, err := prepareLiteFlash("test-lite", bad); err == nil {
			t.Fatal("invalid firmware accepted")
		}
	}
}

func TestLiteSimulatorCreation(t *testing.T) {
	store := &vm.Store{Root: t.TempDir()}
	path := t.TempDir() + "/firmware.bin"
	if err := os.WriteFile(path, liteTestImage(), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := createMCPSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "lite", Profile: vm.ProfileWendyLite, Image: path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if info.Profile != vm.ProfileWendyLite || info.DiskBytes != 0x10000 || info.State != "stopped" {
		t.Fatalf("unexpected simulator: %+v", info)
	}
	if _, err := os.Stat(store.VarsPath("lite")); !os.IsNotExist(err) {
		t.Fatal("Lite created UEFI variables")
	}
	if _, err := createMCPSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "lite", Profile: vm.ProfileWendyLite, Image: path}, nil); err == nil {
		t.Fatal("duplicate accepted")
	}
}

func TestLiteNativeSimulatorRejectsWasmImage(t *testing.T) {
	store := &vm.Store{Root: t.TempDir()}
	path := t.TempDir() + "/wasm.bin"
	if err := os.WriteFile(path, liteTestImage(), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := createLiteSimulator(context.Background(), store, wendymcp.SimulatorCreateOptions{Name: "native", Profile: vm.ProfileWendyLiteNative, Image: path})
	if err == nil || !strings.Contains(err.Error(), "OTA slots") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(store.Dir("native")); !os.IsNotExist(err) {
		t.Fatal("incompatible image created a simulator")
	}
}

func TestLiteNativeSimulatorFirmware(t *testing.T) {
	image := os.Getenv("WENDY_TEST_LITE_NATIVE_FIRMWARE")
	if image == "" {
		t.Skip("set WENDY_TEST_LITE_NATIVE_FIRMWARE to a merged native firmware image")
	}
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	store, err := vm.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	info, err := createLiteSimulator(ctx, store, wendymcp.SimulatorCreateOptions{Name: "native", Profile: vm.ProfileWendyLiteNative, Image: image})
	if err != nil {
		t.Fatal(err)
	}
	if info.Profile != vm.ProfileWendyLiteNative {
		t.Fatalf("profile: %s", info.Profile)
	}
	t.Cleanup(func() { _ = store.Stop("native", true, time.Second) })
	target, err := connectSimulatorChoice(ctx, &simulatorChoice{Name: "native"}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	di, err := target.Provider.GetDeviceInfo(ctx, *target.External)
	if err != nil {
		t.Fatal(err)
	}
	if !di.NativeAppSupport {
		t.Fatal("native firmware did not advertise native app support")
	}

	// Re-upload the native firmware's app image through WendyCom OTA, then
	// verify the bootloader selected the other slot after a reboot.
	flash, err := LoadEspFlashImage(image)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := flash.findPartition("ota_0")
	if err != nil {
		t.Fatal(err)
	}
	nextSlot, err := flash.findPartition("ota_1")
	if err != nil {
		t.Fatal(err)
	}
	wantBoot := fmt.Sprintf("Loaded app from partition at offset 0x%x", nextSlot.Offset)
	if uint64(slot.Offset)+uint64(slot.Size) > uint64(len(flash.Bytes())) {
		t.Fatal("truncated native app partition")
	}
	appPath := t.TempDir() + "/native.bin"
	if err := os.WriteFile(appPath, flash.Bytes()[slot.Offset:slot.Offset+slot.Size], 0600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Status("native")
	if err != nil {
		t.Fatal(err)
	}
	client := liteclient.NewWendyLiteClient()
	if err := client.ConnectInsecureContext(ctx, fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort)); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.PushApp(appPath, liteclient.AppTypeNative, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.ResetTargetDevice(true, 0); err != nil {
		t.Fatal(err)
	}
	client.Close()
	for {
		log, _ := os.ReadFile(store.LogPath("native"))
		if strings.Contains(string(log), wantBoot) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("native OTA did not boot: %s", log)
		case <-time.After(100 * time.Millisecond):
		}
	}
	reconnected, err := connectSimulatorChoice(ctx, &simulatorChoice{Name: "native"}, true)
	if err != nil {
		t.Fatal(err)
	}
	reconnected.Close()
	if err := store.StopContext(ctx, "native", false, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// Opt-in hardware-free integration test using a real merged Wendy Lite build.
func TestLiteSimulatorFirmware(t *testing.T) {
	image := os.Getenv("WENDY_TEST_LITE_FIRMWARE")
	if image == "" {
		t.Skip("set WENDY_TEST_LITE_FIRMWARE and put esp-emu on PATH")
	}
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	store, err := vm.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, err = createLiteSimulator(ctx, store, wendymcp.SimulatorCreateOptions{Name: "lite", Image: image})
	if err != nil {
		t.Fatal(err)
	}
	picked, err := connectSimulatorChoice(ctx, &simulatorChoice{Name: "lite"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if picked.External == nil || picked.External.ProviderKey != "wendy-lite" {
		t.Fatalf("wrong target: %+v", picked)
	}
	picked.Close()
	t.Cleanup(func() { _ = store.Stop("lite", true, time.Second) })
	st, err := store.Status("lite")
	if err != nil {
		t.Fatal(err)
	}
	c := liteclient.NewWendyLiteClient()
	attempt, done := context.WithTimeout(ctx, 5*time.Second)
	err = c.ConnectInsecureContext(attempt, fmt.Sprintf("127.0.0.1:%d", st.State.AgentPort))
	done()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// A valid WASM module exporting an empty _start. Execute it through the
	// firmware's WAMR runtime, then verify the same app survives a cold boot.
	wasm, _ := hex.DecodeString("0061736d0100000001040160000003020100070a01065f737461727400000a040102000b")
	appPath := t.TempDir() + "/smoke.wasm"
	if err := os.WriteFile(appPath, wasm, 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.PushApp(appPath, liteclient.AppTypeWasm, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.StartApp(); err != nil {
		t.Fatal(err)
	}
	c.Close()

	if err := store.StopContext(ctx, "lite", false, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	st, err = store.Status("lite")
	if err != nil || st.Running {
		t.Fatalf("stop: %+v %v", st, err)
	}
	picked, err = connectSimulatorChoice(ctx, &simulatorChoice{Name: "lite"}, true)
	if err != nil {
		t.Fatal(err)
	}
	picked.Close()
	if err := store.StopContext(ctx, "lite", false, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(store.LogPath("lite"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "invalid WASM binary") || !strings.Contains(string(log), "WASM module finished") {
		t.Fatalf("app was not persisted: %s", log)
	}
}

func TestPublishedLiteSimulatorImage(t *testing.T) {
	serveManifests(t, map[string]string{
		"manifests/master.json": `{"firmware":{"esp32c6_net":{"latest":"0.16.0","manifest_path":"net.json"},"esp32c6":{"latest":"0.9.0","manifest_path":"legacy.json"}}}`,
		"net.json":              `{"chip_id":"esp32c6_net","versions":{"0.16.0":{"path":"new.bin"}}}`,
		"legacy.json":           `{"chip_id":"esp32c6","versions":{"0.9.0":{"path":"old.bin"}}}`,
	})
	for _, tc := range []struct{ version, file string }{{"", "new.bin"}, {"0.9.0", "old.bin"}} {
		info, err := publishedLiteSimulatorImage(context.Background(), vm.ProfileWendyLite, tc.version, false)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(info.DownloadURL, "/"+tc.file) {
			t.Errorf("version %q resolved to %s", tc.version, info.DownloadURL)
		}
	}
	if _, err := publishedLiteSimulatorImage(context.Background(), vm.ProfileWendyLite, "", true); err == nil || !strings.Contains(err.Error(), "--from-source") {
		t.Fatalf("missing nightly: %v", err)
	}
}

func TestLiteSimulatorDownloadBounds(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		manifestSize, contentLength int64
		bodySize, wantRead          int64
		wantError                   string
		wantRequest                 bool
	}{
		{name: "known size", manifestSize: 1024, contentLength: 1024, bodySize: 1024, wantRead: 1024, wantRequest: true},
		{name: "unknown size", contentLength: -1, bodySize: 1024, wantRead: 1024, wantRequest: true},
		{name: "negative manifest", manifestSize: -1, wantError: "manifest size"},
		{name: "oversized manifest", manifestSize: maxLiteFirmwareBytes + 1, wantError: "manifest size"},
		{name: "oversized declared size", contentLength: maxLiteFirmwareBytes + 1, wantRequest: true, wantError: "Content-Length"},
		{name: "declared size exceeds manifest", manifestSize: 1024, contentLength: 1025, wantRequest: true, wantError: "Content-Length"},
		{name: "stream exceeds manifest", manifestSize: 1024, contentLength: -1, bodySize: 2048, wantRead: 1025, wantRequest: true, wantError: "download limit"},
		{name: "stream exceeds absolute limit", contentLength: -1, bodySize: maxLiteFirmwareBytes + 1024, wantRead: maxLiteFirmwareBytes + 1, wantRequest: true, wantError: "download limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			body := &liteDownloadBody{}
			requested := false
			http.DefaultTransport = cliUpdateTransport(func(req *http.Request) (*http.Response, error) {
				requested = true
				return &http.Response{
					StatusCode: http.StatusOK, ContentLength: tc.contentLength,
					Body: io.NopCloser(io.LimitReader(body, tc.bodySize)), Header: make(http.Header),
				}, nil
			})
			path, err := downloadLiteSimulatorImage(context.Background(), dir, &imageInfo{
				DownloadURL: "https://example.test/firmware.bin", ImageSize: tc.manifestSize,
			})
			if requested != tc.wantRequest || body.read != tc.wantRead {
				t.Fatalf("requested=%v bytes read=%d; want requested=%v bytes read=%d", requested, body.read, tc.wantRequest, tc.wantRead)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || path != "" {
					t.Fatalf("path=%q error=%v; want %q and no path", path, err, tc.wantError)
				}
				files, err := os.ReadDir(dir)
				if err != nil || len(files) != 0 {
					t.Fatalf("failed download left files: %v, %v", files, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			stat, err := os.Stat(path)
			if err != nil || stat.Size() != tc.bodySize {
				t.Fatalf("downloaded file: %v, %v", stat, err)
			}
		})
	}
}

type liteDownloadBody struct{ read int64 }

func (r *liteDownloadBody) Read(p []byte) (int, error) {
	clear(p)
	r.read += int64(len(p))
	return len(p), nil
}
