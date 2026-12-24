//go:build darwin || linux || windows

package commands

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	liteinstall "github.com/wendylabsinc/wendy/go/installer/lite"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/espflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/litecompanion"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/processoutput"
	"github.com/wendylabsinc/wendy/go/litebuild"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

// TestInstallPickerLiteBuildFirst checks that the configurator entry is the
// first entry of the Microcontrollers tab, before the catalog targets.
func TestInstallPickerLiteBuildFirst(t *testing.T) {
	items := []tui.PickerItem{
		{Name: "Raspberry Pi 5", Section: "WendyOS", SortKey: "0_wendyos_raspberry pi 5", Value: "raspberry-pi-5"},
		// The SortKey of runOSInstall's target entries.
		{Name: "ESP32-C5", Section: "Wendy Lite", SortKey: "1_lite_esp32-c5", Value: "wlite_target_esp32c5"},
		liteBuildPickerItem(),
	}
	m := newInstallPickerModel(items)
	m = updateInstallPicker(m, tea.KeyMsg{Type: tea.KeyShiftTab})
	if got := m.tabs[m.active].label; got != "Microcontrollers" {
		t.Fatalf("active tab = %q, want Microcontrollers", got)
	}
	view := m.View()
	entry, target := strings.Index(view, "ESP32 platform"), strings.Index(view, "ESP32-C5")
	if entry < 0 || target < 0 || entry > target {
		t.Fatalf("the ESP32 platform entry is not first in the tab:\n%s", view)
	}
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(tabbedPickerModel)
	if m.selected == nil || m.selected.Value != liteBuildValue {
		t.Fatalf("selection = %+v, want %q", m.selected, liteBuildValue)
	}
}

// liteBuildStepsConf has the attributes that liteBuildSteps reads: the chip,
// the ESP-IDF version, the --preview flag and the ESP-NOW companion, each set
// by a rule, as in wendy-lite's master_config.yaml.
const liteBuildStepsConf = `
attributes:
  board: {type: string, enum: [seeed_xiao, esp32s31_korvo_1, dfr1172_firebeetle_2]}
  chip: {type: string, enum: [esp32s3, esp32s31, esp32p4]}
  idf_version: {type: string, enum: ["6.0.3", "6.1"]}
  idf_preview: {type: boolean}
  espnow_companion: {type: boolean}
  espnow_companion_idf: {type: string, enum: ["6.0.3"]}
  app_type: {type: string, enum: [native, wasm]}
rules:
  - if: board == "seeed_xiao"
    set: {chip: esp32s3}
  - if: board == "esp32s31_korvo_1"
    set: {chip: esp32s31}
  - if: board == "dfr1172_firebeetle_2"
    set: {chip: esp32p4}
  - if: chip == "esp32s31"
    set: {idf_version: "6.1", idf_preview: true}
  - else:
    set: {idf_version: "6.0.3", idf_preview: false}
  - if: board == "dfr1172_firebeetle_2"
    set: {espnow_companion: true}
  - else:
    set: {espnow_companion: false}
  - if: espnow_companion
    set: {espnow_companion_idf: "6.0.3"}
  - if: app_type == "native"
    sdkconfig: CONFIG_NATIVE=y
`

func TestLiteBuildSteps(t *testing.T) {
	m, err := litebuild.Load([]byte(liteBuildStepsConf), "test")
	if err != nil {
		t.Fatal(err)
	}
	solver, err := litebuild.NewSolver(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args         []string
		chip         string
		eimVersion   string
		build        []string
		companionIDF string
	}{
		{[]string{"board=seeed_xiao", "app_type=native"}, "esp32s3", "v6.0.3", []string{"build"}, ""},
		{[]string{"board=esp32s31_korvo_1", "app_type=native"}, "esp32s31", "v6.1", []string{"--preview", "build"}, ""},
		{[]string{"board=dfr1172_firebeetle_2", "app_type=native"}, "esp32p4", "v6.0.3", []string{"build"}, "v6.0.3"},
	} {
		t.Run(tc.chip, func(t *testing.T) {
			inputs, err := m.ParseAssignments(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			sol, err := solver.Evaluate(inputs, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := litefirmware.Steps(m, &litebuild.Result{Inputs: inputs, Solution: sol})
			if err != nil {
				t.Fatal(err)
			}
			if b.Chip != tc.chip || b.EIMVersion != tc.eimVersion {
				t.Errorf("chip %s, ESP-IDF %s; want %s, %s", b.Chip, b.EIMVersion, tc.chip, tc.eimVersion)
			}
			if got := b.IDFArgs("build"); !slices.Equal(got, tc.build) {
				t.Errorf("idf.py arguments = %v, want %v", got, tc.build)
			}
			if !slices.Equal(b.Configure, tc.args) {
				t.Errorf("configure.py arguments = %v, want %v", b.Configure, tc.args)
			}
			if _, err := espflash.ChipForTarget(b.Chip); err != nil {
				t.Errorf("the flasher does not know the chip: %v", err)
			}
			if b.CompanionIDF != tc.companionIDF {
				t.Errorf("companion ESP-IDF %q, want %q", b.CompanionIDF, tc.companionIDF)
			}
		})
	}
}

// A companion needs its ESP-IDF version, and an ESP32-P4 host to install it.
func TestLiteBuildStepsCompanionErrors(t *testing.T) {
	m, err := litebuild.Load([]byte(liteBuildStepsConf), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		values map[string]any
		want   string
	}{
		"no ESP-IDF version": {
			map[string]any{"chip": "esp32p4", "idf_version": "6.0.3", "idf_preview": false, "espnow_companion": true},
			"has no espnow_companion_idf",
		},
		"not a P4": {
			map[string]any{"chip": "esp32s3", "idf_version": "6.0.3", "idf_preview": false, "espnow_companion": true, "espnow_companion_idf": "6.0.3"},
			"only an ESP32-P4 can install one",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := litefirmware.Steps(m, &litebuild.Result{Solution: &litebuild.Solution{Values: tc.values}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// build.sh is a bash script: Windows cannot build the companion.
func TestCheckLiteCompanionHost(t *testing.T) {
	companion := litefirmware.Plan{CompanionIDF: "v6.0.3"}
	for _, goos := range []string{"darwin", "linux"} {
		if err := liteinstall.CheckCompanionHost(goos, companion.CompanionIDF); err != nil {
			t.Errorf("%s: %v, want nil", goos, err)
		}
	}
	if err := liteinstall.CheckCompanionHost("windows", companion.CompanionIDF); err == nil || !strings.Contains(err.Error(), "only on macOS and Linux") {
		t.Errorf("windows: %v, want the macOS and Linux error", err)
	}
	if err := liteinstall.CheckCompanionHost("windows", ""); err != nil {
		t.Errorf("windows without companion: %v, want nil", err)
	}
}

// stubLiteCompanionBuild replaces build.sh with a function that writes the
// outputs of build.sh with version id and image data, and counts the runs.
func stubLiteCompanionBuild(t *testing.T, id string, data []byte) *int {
	t.Helper()
	runs := 0
	prev := runLiteCompanionBuildFn
	t.Cleanup(func() { runLiteCompanionBuildFn = prev })
	runLiteCompanionBuildFn = func(_ context.Context, _ io.Writer, dir, eimVersion, staging string, _ bool) error {
		runs++
		if eimVersion != "v6.0.3" {
			t.Errorf("ESP-IDF %s, want v6.0.3", eimVersion)
		}
		// build.sh refuses a staging folder that already has slave/.
		slave := filepath.Join(dir, staging, "slave")
		if _, err := os.Stat(slave); err == nil {
			t.Errorf("the staging folder of the last build is still there")
		}
		built := filepath.Join(slave, "build")
		if err := os.MkdirAll(filepath.Join(built, "config"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(built, "config", "sdkconfig.json"), []byte(`{"APP_PROJECT_VER": "`+id+`"}`), 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(built, "network_adapter.bin"), data, 0o644)
	}
	return &runs
}

func TestBuildLiteCompanion(t *testing.T) {
	dir := t.TempDir()
	// A build that failed: a staging folder, no build ID.
	if err := os.MkdirAll(filepath.Join(dir, litecompanion.Folder, litecompanion.Staging, "slave"), 0o755); err != nil {
		t.Fatal(err)
	}
	runs := stubLiteCompanionBuild(t, "wendy-abc", []byte("radio"))

	check := func(c *liteCompanionDownload) {
		t.Helper()
		if c.companion.BuildID != "wendy-abc" || string(c.data) != "radio" || c.companion.SizeBytes != 5 {
			t.Fatalf("companion %+v %q, want wendy-abc with the built image", c.companion, c.data)
		}
	}
	c, err := buildLiteCompanion(context.Background(), io.Discard, dir, "v6.0.3", false)
	if err != nil {
		t.Fatal(err)
	}
	check(c)

	// The next build of the commit reuses it.
	c, err = buildLiteCompanion(context.Background(), io.Discard, dir, "v6.0.3", false)
	if err != nil {
		t.Fatal(err)
	}
	check(c)
	if *runs != 1 {
		t.Fatalf("build.sh ran %d times, want 1", *runs)
	}
}

func TestFinishLiteBuildLogWarnsWhenRemovalFails(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "*.log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	path := file.Name()
	if runtime.GOOS == "windows" {
		// The second handle keeps the log locked after the writer closes.
		locked, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = locked.Close() })
	} else {
		// The writer keeps its open file. Removal encounters a nonempty directory.
		if err := os.Rename(path, path+".retained"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "entry"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var console bytes.Buffer
	capture := processoutput.New(&console, io.Discard, file, false, nil)
	_, _ = io.WriteString(capture, "compiling firmware\n")
	if err := finishLiteBuildLog(t.Context(), &console, io.Discard, capture, file, nil); err != nil {
		t.Fatalf("cleanup blocked the successful build: %v", err)
	}
	if got := console.String(); !strings.Contains(got, "⚠ could not remove Wendy Lite build log "+strconv.Quote(path)) || strings.Contains(got, liteBuildLogHint(path)) {
		t.Errorf("expected only a cleanup warning for %q, got %q", path, got)
	}
}

func TestFinishLiteBuildLogFailure(t *testing.T) {
	const diagnostic = "main.c:1: error: compiler failed"
	for _, tc := range []struct {
		name, output, report string
		verbose              bool
	}{
		{"compiler error", diagnostic, "\nerrors found in the log:\n" + diagnostic + "\n\n", false},
		{"no match", "build stopped", "\n", false},
		{"verbose", diagnostic, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			file, err := os.CreateTemp(t.TempDir(), "*.log")
			if err != nil {
				t.Fatal(err)
			}
			capture := processoutput.New(&stdout, &stderr, file, tc.verbose, nil)
			capture.StartStep("Building...")
			io.WriteString(capture, tc.output)
			failure := errors.New("build failed")
			if err := finishLiteBuildLog(t.Context(), &stdout, &stderr, capture, file, failure); err != failure {
				t.Fatalf("unexpected build error: %v", err)
			}
			wantOut := "Building...\n"
			wantErr := tc.report + "For more details, see the full log at " + file.Name() + "\n"
			if tc.verbose {
				wantOut += tc.output
			}
			if stdout.String() != wantOut || stderr.String() != wantErr {
				t.Fatalf("stdout = %q, stderr = %q, want %q and %q", stdout.String(), stderr.String(), wantOut, wantErr)
			}
			if log, err := os.ReadFile(file.Name()); err != nil || string(log) != "Building...\n"+tc.output {
				t.Fatalf("unexpected retained log %q, %v", log, err)
			}
		})
	}
}

func TestFinishLiteBuildLogInterrupted(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		name := "quiet"
		if verbose {
			name = "verbose"
		}
		t.Run(name, func(t *testing.T) {
			var console, stderr bytes.Buffer
			file, err := os.CreateTemp(t.TempDir(), "*.log")
			if err != nil {
				t.Fatal(err)
			}
			capture := processoutput.New(&console, &stderr, file, verbose, nil)
			const content = "compiling firmware\n"
			_, _ = io.WriteString(capture, content)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			// Some subprocess checks return an exit error after being killed.
			err = finishLiteBuildLog(ctx, &console, &stderr, capture, file, errors.New("signal: killed"))
			hint := "For more details, see the full log at " + file.Name()
			want := "Operation interrupted\n" + hint
			var diagnostic interface{ CLIMessage() string }
			if !errors.Is(err, context.Canceled) || !errors.As(err, &diagnostic) || diagnostic.CLIMessage() != want {
				t.Fatalf("unexpected interruption: %v", err)
			}
			if steps := NextSteps(err); !slices.Equal(steps, []string{hint}) {
				t.Fatalf("unexpected interruption steps: %v", steps)
			}
			wantConsole := ""
			if verbose {
				wantConsole = content
			}
			if console.String() != wantConsole || stderr.Len() != 0 {
				t.Fatalf("unexpected replay: stdout %q, stderr %q", console.String(), stderr.String())
			}
			if log, err := os.ReadFile(file.Name()); err != nil || string(log) != content {
				t.Fatalf("unexpected retained log: %q, %v", log, err)
			}
		})
	}
}

func stubLiteBuildEIM(t *testing.T, installed bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake eim uses a POSIX shell")
	}
	bin := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	checkout := t.TempDir()
	t.Setenv("TEST_IDF_CHECKOUT", checkout)
	writeLiteProject(t, checkout, map[string]string{
		"tools/idf.py": "",
		"examples/get-started/hello_world/CMakeLists.txt": "project(hello_world)",
	})
	if installed {
		writeLiteProject(t, checkout, map[string]string{"installed": ""})
	}
	python := filepath.Join(bin, "python3")
	t.Setenv("TEST_PYTHON", python)
	if err := os.WriteFile(python, []byte("#!/bin/sh\necho Python 3.13.18\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	const eim = `#!/bin/sh
case "$1" in
--version) echo "eim 0.20.1" ;;
--locale) if [ -f "$TEST_IDF_CHECKOUT/installed" ]; then echo "- v6.0.3 [ok] [$TEST_IDF_CHECKOUT]"; fi ;;
install)
	if [ "$2" = --help ]; then echo --idf-tools; else : > "$TEST_IDF_CHECKOUT/installed"; fi ;;
run)
	case "$2" in
	*WENDY_PYTHON*) printf '%s\n' WENDY_PYTHON /fixture/venv/python 3.13.18 "$TEST_PYTHON" "$TEST_IDF_CHECKOUT" ;;
	*idf.py*--version) echo "ESP-IDF v6.0.3" ;;
	*idf.py*build) echo "hello_world: missing header" >&2; exit 1 ;;
	"cmake --version") echo "cmake version 3.22.0" ;;
	"ninja --version"|"riscv32-esp-elf-gcc --version") echo "1.0" ;;
	*espnow-companion/build.sh*) echo "compiling companion with $3" >&2 ;;
	*) exit 2 ;;
	esac ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "eim"), []byte(eim), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestLiteBuildSmokeFailureBeforeReinstall(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run("verbose="+strconv.FormatBool(verbose), func(t *testing.T) {
			stubLiteBuildEIM(t, false)
			var stdout, stderr bytes.Buffer
			file, err := os.CreateTemp(t.TempDir(), "*.log")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = file.Close() })
			capture := processoutput.New(&stdout, &stderr, file, verbose, nil)
			const diagnostic = "hello_world: missing header\n"
			prompts := stubLiteRepairs(t, true, func(string) bool {
				if stderr.String() != diagnostic {
					t.Errorf("stderr before confirmation = %q, want %q", stderr.String(), diagnostic)
				}
				return false
			}, nil)
			toolchain := espidftoolchain.EIMToolchain{Version: "v6.0.3", Target: "esp32c6"}
			err = ensureLiteEIMToolchain(t.Context(), toolchain, capture, true)
			if len(*prompts) != 1 || err == nil || !strings.Contains(err.Error(), "building ESP-IDF hello_world") {
				t.Fatalf("prompts = %q, error = %v", *prompts, err)
			}
			if got := finishLiteBuildLog(t.Context(), &stdout, &stderr, capture, file, err); got != err {
				t.Fatalf("unexpected build error: %v", got)
			}
			want := diagnostic
			if !verbose {
				want += "\n"
			}
			want += liteBuildLogHint(file.Name()) + "\n"
			if stderr.String() != want {
				t.Errorf("stderr after declining = %q, want %q", stderr.String(), want)
			}
		})
	}
}

func TestBuildLiteCompanionToolchainStep(t *testing.T) {
	stubLiteBuildEIM(t, true)

	var console bytes.Buffer
	file, err := os.CreateTemp(t.TempDir(), "*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	capture := processoutput.New(&console, io.Discard, file, false, nil)
	capture.StartStep("Building Wendy Lite...")
	if err := runLiteCompanionBuildFn(t.Context(), capture, t.TempDir(), "v6.0.3", litecompanion.Staging, false); err != nil {
		t.Fatal(err)
	}
	if err := capture.Finish(false); err != nil {
		t.Fatal(err)
	}
	want := "Building Wendy Lite...\nBuilding Wendy Lite ESP-NOW companion...\n"
	if console.String() != want {
		t.Fatalf("unexpected steps %q", console.String())
	}
	if log, err := os.ReadFile(file.Name()); err != nil || !strings.Contains(string(log), "compiling companion with v6.0.3\n") {
		t.Fatalf("unexpected build log %q, %v", log, err)
	}
}

// Without a version, the build is refused and nothing is kept for the next one.
func TestBuildLiteCompanionWithoutVersion(t *testing.T) {
	dir := t.TempDir()
	stubLiteCompanionBuild(t, "", []byte("radio"))
	if _, err := buildLiteCompanion(context.Background(), io.Discard, dir, "v6.0.3", false); err == nil || !strings.Contains(err.Error(), "has no APP_PROJECT_VER") {
		t.Fatalf("got %v, want the missing version error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, litecompanion.Folder, litecompanion.BuildID)); !os.IsNotExist(err) {
		t.Fatalf("%s: %v, want none", litecompanion.BuildID, err)
	}
}

// A built companion goes to the device from a temporary file, removed after.
func TestLiteCompanionFileOfLocalBuild(t *testing.T) {
	c := newLiteCompanion("wendy-abc", []byte("radio"))
	path, err := c.file(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "radio" {
		t.Fatalf("file %q: %q, %v; want the image", path, data, err)
	}
	c.close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s after close: %v, want removed", path, err)
	}
}

func TestWendyConfPayload(t *testing.T) {
	conf := &litepb.WendyConf{DeviceName: proto.String("lite-1")}
	payload, err := wendyConfPayload(conf)
	if err != nil {
		t.Fatal(err)
	}
	if string(payload[:4]) != "WYC0" {
		t.Fatalf("magic = %q, want WYC0", payload[:4])
	}
	if n := binary.LittleEndian.Uint32(payload[4:8]); int(n) != len(payload)-8 {
		t.Fatalf("length = %d, want %d", n, len(payload)-8)
	}
	var got litepb.WendyConf
	if err := proto.Unmarshal(payload[8:], &got); err != nil {
		t.Fatal(err)
	}
	if got.GetDeviceName() != "lite-1" {
		t.Errorf("device name = %q, want lite-1", got.GetDeviceName())
	}
}

// liteTestCommits are the commits of liteTestRepo.
type liteTestCommits struct {
	old     string // tag v0.9.0, without master configuration
	release string // tag v1.0.0, the latest release
	nightly string // timestamped nightly tag
	branch  string // the tip of the branch feature/x
	future  string // the tip of the branch future: master configuration format 2.0
	broken  string // the tip of the branch broken: format 1.0 with an unknown key
}

// liteTestRepo makes a local wendy-lite repository, which the tests clone
// through a file:// URL, as the flow clones GitHub. Its commits change
// file.txt to "old", "release", "nightly", "branch", "future" and "broken";
// all but the first have a master configuration, "future" in format 2.0 and
// "broken" in format 1.0 with a key that the CLI rejects. It returns the URL
// and the commits.
func liteTestRepo(t *testing.T) (string, liteTestCommits) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := filepath.Join(t.TempDir(), "wendy-lite")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", name)
	}
	commit := func(content string) string {
		t.Helper()
		write("file.txt", content)
		git("commit", "--quiet", "-m", content)
		return git("rev-parse", "HEAD")
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "--quiet")
	// As GitHub: fetches of a commit hash, and without the file contents.
	git("config", "uploadpack.allowAnySHA1InWant", "true")
	git("config", "uploadpack.allowFilter", "true")
	var c liteTestCommits
	c.old = commit("old")
	git("tag", "v0.9.0")
	write(litebuild.MasterConfFile, "attributes: {}\n")
	c.release = commit("release")
	git("tag", "v1.0.0")
	c.nightly = commit("nightly")
	git("tag", "nightly-20261221T095359")
	git("checkout", "--quiet", "-b", "feature/x")
	c.branch = commit("branch")
	git("checkout", "--quiet", "-b", "future")
	write(litebuild.MasterConfFile, "format_version: \"2.0\"\nattributes: {}\nnew_section: {}\n")
	c.future = commit("future")
	git("checkout", "--quiet", "-b", "broken")
	write(litebuild.MasterConfFile, "format_version: \"1.0\"\nattributes: {}\nnew_section: {}\n")
	c.broken = commit("broken")
	return "file://" + filepath.ToSlash(repo), c
}

// setLiteBuildRoot makes the build cache a temporary folder.
func setLiteBuildRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "wendy-lite-build")
	orig := liteBuildRoot
	t.Cleanup(func() { liteBuildRoot = orig })
	liteBuildRoot = func() (string, error) { return root, nil }
	return root
}

// TestOpenLiteBuildFolder opens the build folders of the versions in the
// cache, refuses a version without master configuration, and checks the
// cache lock.
func TestOpenLiteBuildFolder(t *testing.T) {
	url, commits := liteTestRepo(t)
	root := setLiteBuildRoot(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		nightly bool
		version string
		content string
		want    litebuild.Source
	}{
		// A commit that is not the tip of a branch.
		{name: "hash", version: commits.release, content: "release", want: litebuild.Source{Name: commits.release, Version: commits.release, Commit: commits.release}},
		{name: "latest release", content: "release", want: litebuild.Source{Name: "1.0.0", Version: "1.0.0", Commit: commits.release}},
		{name: "release", version: "1.0.0", content: "release", want: litebuild.Source{Name: "1.0.0", Version: "1.0.0", Commit: commits.release}},
		{name: "nightly", nightly: true, content: "nightly", want: litebuild.Source{Name: "nightly-20261221T095359", Version: commits.nightly, Commit: commits.nightly}},
		{name: "branch", version: "feature/x", content: "branch", want: litebuild.Source{Name: "feature/x", Version: commits.branch, Commit: commits.branch}},
	} {
		var out bytes.Buffer
		dir, src, release, err := openLiteBuildFolder(ctx, &out, url, tc.nightly, tc.version)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		release()
		if tc.nightly && !strings.Contains(out.String(), tc.want.String()) {
			t.Errorf("missing selected tag and commit in %q", out.String())
		}
		if src != tc.want || dir != filepath.Join(root, litebuild.BuildFolderName(tc.want.Commit)) {
			t.Errorf("%s: folder %s of %+v, want the folder of %+v", tc.name, dir, src, tc.want)
		}
		data, err := os.ReadFile(filepath.Join(dir, "file.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != tc.content {
			t.Errorf("%s: the folder has %q, want %q", tc.name, data, tc.content)
		}
	}

	// A version without master configuration: an error that names it, and
	// the cache does not change.
	before := liteBuildFolders(t, root)
	if _, _, _, err := openLiteBuildFolder(ctx, io.Discard, url, false, "0.9.0"); err == nil || err.Error() != "Wendy Lite 0.9.0 is not compatible with this version of the CLI. Specify a Wendy Lite version with --version" {
		t.Errorf("version without master configuration: %v", err)
	}
	if after := liteBuildFolders(t, root); !slices.Equal(after, before) {
		t.Errorf("the build folders changed from %q to %q", before, after)
	}

	// A newer master configuration format: update the CLI or choose
	// another version, and the cache does not change.
	newer := "Wendy Lite future (" + commits.future[:7] + ") needs a newer version of the CLI. Update the CLI or specify a Wendy Lite version with --version"
	if _, _, _, err := openLiteBuildFolder(ctx, io.Discard, url, false, "future"); err == nil || err.Error() != newer {
		t.Errorf("newer format: %v", err)
	}
	if after := liteBuildFolders(t, root); !slices.Equal(after, before) {
		t.Errorf("the build folders changed from %q to %q", before, after)
	}

	// A master configuration that the CLI rejects: the same error, with
	// "verify the CLI", and the cache does not change.
	rejected := "Wendy Lite broken (" + commits.broken[:7] + ") is not compatible with this version of the CLI. Verify that the CLI is up-to-date or specify a Wendy Lite version with --version"
	if _, _, _, err := openLiteBuildFolder(ctx, io.Discard, url, false, "broken"); err == nil || err.Error() != rejected {
		t.Errorf("rejected master configuration: %v", err)
	}
	if after := liteBuildFolders(t, root); !slices.Equal(after, before) {
		t.Errorf("the build folders changed from %q to %q", before, after)
	}

	// While a build holds the cache, another one stops.
	_, _, release, err := openLiteBuildFolder(ctx, io.Discard, url, false, "")
	if err != nil {
		t.Fatalf("the cache stayed locked after the failure: %v", err)
	}
	if _, _, _, err := openLiteBuildFolder(ctx, io.Discard, url, false, ""); err == nil || !strings.Contains(err.Error(), "another Wendy Lite build is running") {
		t.Errorf("with the cache locked: %v", err)
	}
	release()

	// An unknown ref: an error naming it, and the cache is unlocked.
	if _, _, _, err := openLiteBuildFolder(ctx, io.Discard, url, false, "does-not-exist"); err == nil || !strings.Contains(err.Error(), "does-not-exist") {
		t.Errorf("unknown ref: %v, want an error naming it", err)
	}
	_, _, release, err = openLiteBuildFolder(ctx, io.Discard, url, false, "")
	if err != nil {
		t.Fatalf("the cache stayed locked after the failure: %v", err)
	}
	release()
}

// liteBuildFolders returns the names of the folders in the build cache root.
func liteBuildFolders(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestLiteBuildConfigureReason(t *testing.T) {
	dir := t.TempDir()
	const profile = `{"board":"seeed_xiao"}`
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reason := func() string {
		t.Helper()
		r, err := litefirmware.ConfigureReason(context.Background(), dir, profile, "1.2.3", "v6.0.3")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	if r := reason(); !strings.Contains(r, "not configured") {
		t.Errorf("without sdkconfig: %q", r)
	}
	write("sdkconfig", litebuild.BuildProfileLine(profile)+"\n"+litebuild.VersionOption+"=\"1.2.3\"\n")
	if r := reason(); !strings.Contains(r, "CMake") {
		t.Errorf("without CMakeCache.txt: %q", r)
	}
	write("build/CMakeCache.txt", "")
	if r := reason(); r != "" {
		t.Errorf("configured: %q", r)
	}
	write("build/project_description.json", `{"git_revision": "v6.0.3-dirty"}`)
	if r := reason(); r != "" {
		t.Errorf("configured with the same ESP-IDF: %q", r)
	}
	write("build/project_description.json", `{"git_revision": "v6.1"}`)
	if r := reason(); !strings.Contains(r, "ESP-IDF v6.1") {
		t.Errorf("configured with another ESP-IDF: %q", r)
	}
}

func TestLiteBuildConfigureReasonChangedPython(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test EIM executable is a shell script")
	}
	dir, bin := t.TempDir(), t.TempDir()
	const profile = `{"board":"seeed_xiao"}`
	writeLiteProject(t, dir, map[string]string{
		"sdkconfig":                      litebuild.BuildProfileLine(profile) + "\n" + litebuild.VersionOption + "=\"1.2.3\"\n",
		"build/project_description.json": `{"git_revision": "v6.0.3"}`,
	})
	eim := filepath.Join(bin, "eim")
	if err := os.WriteFile(eim, []byte("#!/bin/sh\nprintf '%s\\n' WENDY_PYTHON '/active env/bin/python' '3.13.18' /base/bin/python /esp-idf\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct{ configured, want string }{
		{"/active env/bin/python", ""},
		{"/active env/bin/python3", "the ESP-IDF Python interpreter path changed"},
		{"/previous env/bin/python", "the ESP-IDF Python interpreter path changed"},
	} {
		writeLiteProject(t, dir, map[string]string{"build/CMakeCache.txt": "PYTHON:UNINITIALIZED=" + tc.configured + "\n"})
		got, err := litefirmware.ConfigureReason(context.Background(), dir, profile, "1.2.3", "v6.0.3")
		if err != nil || got != tc.want {
			t.Fatalf("cached Python %q: got %q, %v, want %q", tc.configured, got, err, tc.want)
		}
	}
}

// TestResetLiteBuildFolder checks that the reset before configure.py deletes
// the ESP-IDF build folder and restores the tracked files, and keeps the
// untracked files.
func TestResetLiteBuildFolder(t *testing.T) {
	url, _ := liteTestRepo(t)
	setLiteBuildRoot(t)
	dir, _, release, err := openLiteBuildFolder(context.Background(), io.Discard, url, false, "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for name, content := range map[string]string{
		"file.txt":             "changed by the build",
		"sdkconfig":            "untracked",
		"build/CMakeCache.txt": "",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := litefirmware.ResetFolder(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "file.txt")); string(data) != "branch" {
		t.Errorf("tracked file = %q, want it restored", data)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "sdkconfig")); string(data) != "untracked" {
		t.Errorf("untracked file = %q, want it kept", data)
	}
	if _, err := os.Stat(filepath.Join(dir, "build")); !os.IsNotExist(err) {
		t.Errorf("the build folder stays: %v", err)
	}
}

func TestLiteBuildEnrollmentCapabilities(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		config string
		want   bool
	}{
		{`{"WENDY_PKI":true,"WENDY_CLOUD":true,"WENDY_WIFI_ENABLED":true}`, true},
		{`{"WENDY_PKI":true,"WENDY_CLOUD":false,"WENDY_WIFI_ENABLED":true}`, false},
		{`{"WENDY_CLOUD":true,"WENDY_WIFI_ENABLED":true}`, false},
		{`{"WENDY_PKI":true,"WENDY_CLOUD":true}`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "config", "sdkconfig.json"), []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		err := liteinstall.CheckBuildEnrollment(dir)
		if (tc.want && err != nil) || (!tc.want && !errors.Is(err, liteinstall.ErrCannotEnroll)) {
			t.Fatalf("capability for %s: got %v, want enrollment supported = %v", tc.config, err, tc.want)
		}
	}
}

func TestLiteBuildProvisioningBeforeCompilation(t *testing.T) {
	stubSessionTerminals(t, true, true, nil)
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	auth := oidcEnrollmentAuth(t)
	auth.CloudGRPC = "prod.example.com:443"
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	stubOrgDeviceNames(t, nil, nil)
	previous := buildLiteFirmwareFn
	t.Cleanup(func() { buildLiteFirmwareFn = previous })
	stop := errors.New("stop at start of compilation")
	for _, tc := range []struct {
		name         string
		defaults     []string
		mode         preEnrollMode
		accessChoice string
		wantEnroll   bool
		wantErr      error
	}{
		{name: "forced with inherited defaults", mode: preEnrollForced, wantEnroll: true},
		{name: "last Cloud setting wins", defaults: []string{"CONFIG_WENDY_CLOUD=n", "CONFIG_WENDY_CLOUD=y", "CONFIG_WENDY_CLOUD_TUNNEL=n"}, mode: preEnrollForced, wantEnroll: true},
		{name: "skip", mode: preEnrollSkip},
		{name: "choose Cloud", mode: preEnrollAuto, accessChoice: accessCloud, wantEnroll: true},
		{name: "choose open", mode: preEnrollAuto, accessChoice: accessOpen},
		{name: "Wi-Fi disabled", defaults: []string{"CONFIG_WENDY_WIFI_ENABLED=n"}, mode: preEnrollForced, wantErr: liteinstall.ErrCannotEnroll},
		{name: "PKI disabled", defaults: []string{"# CONFIG_WENDY_PKI is not set"}, mode: preEnrollChosen, wantErr: liteinstall.ErrCannotEnroll},
		{name: "Cloud disabled", defaults: []string{"CONFIG_WENDY_CLOUD=y", "CONFIG_WENDY_CLOUD=n"}, mode: preEnrollAuto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubEnrollPrompts(t)
			asked := 0
			if tc.accessChoice != "" {
				promptInstallAccess = func(bool) (string, error) {
					asked++
					return tc.accessChoice, nil
				}
			}
			buildLiteFirmwareFn = func(_ context.Context, o liteBuildOptions) (*liteFirmware, error) {
				if o.beforeBuild == nil {
					t.Fatal("install did not request provisioning before the build")
				}
				enroll, err := o.beforeBuild(tc.defaults)
				if err != nil {
					return nil, err
				}
				if enroll != tc.wantEnroll {
					t.Fatalf("compiled enrollment check requested = %v, want %v", enroll, tc.wantEnroll)
				}
				return nil, stop
			}
			err := runLiteBuild(t.Context(), liteBuildOptions{
				wifi:       wifiCLIOptions{NoWifi: true},
				deviceName: "test-board",
				preOpts:    preEnrollOptions{mode: tc.mode},
			})
			if tc.accessChoice != "" && asked != 1 {
				t.Fatalf("access picker called %d times, want once", asked)
			}
			want := tc.wantErr
			if want == nil {
				want = stop
			}
			if !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
		})
	}
}

// An invalid provisioning answer must stop a real install before EIM starts
// setting up ESP-IDF. Seed the build cache so the test works offline.
func TestLiteInstallStopsBeforeToolchain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test EIM executable is a shell script")
	}
	url, commits := liteTestRepo(t)
	setLiteBuildRoot(t)
	dir, _, release, err := openLiteBuildFolder(t.Context(), io.Discard, url, false, commits.release)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := os.WriteFile(litebuild.MasterConfPath(dir), []byte(liteBuildStepsConf), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	eim := filepath.Join(bin, "eim")
	if err := os.WriteFile(eim, []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo eim 0.19.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	stubSessionTerminals(t, false, false, nil)
	err = runLiteBuild(t.Context(), liteBuildOptions{
		version:    commits.release,
		attrs:      map[string]string{"board": "seeed_xiao", "app_type": "native"},
		wifi:       wifiCLIOptions{NoWifi: true},
		preOpts:    preEnrollOptions{mode: preEnrollSkip},
		deviceName: "invalid name",
		out:        io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "--device-name") {
		t.Fatalf("got %v, want a device-name error before toolchain setup", err)
	}
}
