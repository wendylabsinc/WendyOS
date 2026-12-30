package litefirmware

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/litebuild"
)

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
		res, err := ConfigureSimulator(m, src, profile, nil)
		return m, res, err
	}

	// Each simulator profile answers every question, with its values from
	// the master configuration.
	for profile, appType := range map[string]string{vm.ProfileWendyLite: "wasm", vm.ProfileWendyLiteNative: "native"} {
		m, res, err := run(liteSimulatorConf, profile)
		if err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		b, err := Steps(m, res)
		if err != nil || b.Chip != vm.LiteChip {
			t.Fatalf("%s: build: %+v, %v", profile, b, err)
		}
		if err := CheckSimulatorChip(src, profile, b.Chip); err != nil {
			t.Fatalf("%s: %v", profile, err)
		}
		// wendy_net=false is a value of the profile, but the custom board
		// rule sets it: it is not an input.
		want := []string{"board=custom", "chip=esp32c6", "flash_size=8MiB", "app_type=" + appType,
			"sensor_link_av=false", "cloud_tunnel=false", "chain_algorithm=ecdsa_p256"}
		if !slices.Equal(b.Configure, want) {
			t.Fatalf("%s: configure.py arguments %v, want %v", profile, b.Configure, want)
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
	err = CheckSimulatorChip(src, vm.ProfileWendyLiteNative, "esp32s3")
	if err == nil || !strings.Contains(err.Error(), "the profile gives chip esp32s3, but the simulator emulates an esp32c6") {
		t.Fatalf("got %v", err)
	}
}

// Exercise the full source-to-image path with a temporary checkout and
// recording toolchain. No network, ESP-IDF installation or board is used.
func TestBuildSimulatorFromSource(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.WriteFile(litebuild.MasterConfPath(dir), []byte(liteSimulatorConf), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"add", litebuild.MasterConfFile},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "--quiet", "-m", "Simulator profiles"},
	} {
		if _, err := litebuild.Git(ctx, dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	model, err := litebuild.LoadFile(litebuild.MasterConfPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	options := CompileOptions{
		EnsureToolchain: func(_ context.Context, tc espidftoolchain.EIMToolchain, _ io.Writer) error {
			if tc.Target != vm.LiteChip || tc.Version != "v6.0.3" || tc.Preview {
				t.Fatalf("toolchain = %+v", tc)
			}
			calls = append(calls, "ensure")
			return nil
		},
		RunCommand: func(_ context.Context, _ io.Writer, wd, version, name string, args ...string) error {
			if wd != dir || version != "v6.0.3" || len(args) == 0 {
				t.Fatalf("unexpected invocation %s %s %s %q", wd, version, name, args)
			}
			calls = append(calls, name+" "+args[0])
			if name == "python" && !slices.Contains(args, "app_type=native") {
				t.Fatal("simulator profile was lost")
			}
			if args[0] == "merge-bin" {
				if err := os.Mkdir(filepath.Join(wd, "build"), 0700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(wd, "build", "merged-binary.bin"), []byte("test firmware"), 0600)
			}
			return nil
		},
	}
	img, err := BuildSimulator(ctx, dir, model, litebuild.Source{}, vm.ProfileWendyLiteNative, nil, options)
	if err != nil {
		t.Fatal(err)
	}
	if string(img.Bytes()) != "test firmware" || !slices.Equal(calls, []string{"ensure", "python tools/configure.py", "idf.py build", "idf.py merge-bin"}) {
		t.Fatalf("firmware %q, calls %v", img.Bytes(), calls)
	}
}
