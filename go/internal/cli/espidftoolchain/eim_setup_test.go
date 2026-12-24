package espidftoolchain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParseEIMInstallation(t *testing.T) {
	checkout := filepath.Join(t.TempDir(), "checkout [with spaces]", "esp-idf")
	for _, test := range []struct {
		name   string
		line   string
		status string
		bad    bool
	}{
		{name: "legacy", line: "- v6.0.3 (selected) [%s]"},
		{name: "finished", line: "- v6.0.3 (selected) [ok] [%s]", status: "ok"},
		{name: "pending", line: "- v6.0.3 [in progress] [%s]", status: "in progress"},
		{name: "status first", line: "- v6.0.3 [failed] [%s]", status: "failed"},
		{name: "ambiguous", line: "- v6.0.3 [%s]\n- v6.0.3 [/another]", bad: true},
		{name: "missing path", line: "- v6.0.3 invalid %s", bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := "- v6.0.30 [/unrelated]\n" + fmt.Sprintf(test.line, checkout)
			installation, err := parseEIMInstallation(output, DefaultVersion)
			if test.bad {
				if err == nil {
					t.Fatalf("accepted %q", output)
				}
			} else if err != nil || installation != (eimInstallation{path: checkout, status: test.status}) {
				t.Fatalf("got %#v, %v", installation, err)
			}
		})
	}
}

func TestSupportedEIMPython(t *testing.T) {
	for _, tc := range []struct {
		eim, python string
		want        bool
	}{
		{"0.19.0", "3.12.9", false},
		{"0.19.0", "3.13.0", true},
		{"0.19.0", "3.14.9", true},
		{"0.19.0", "3.15.0", false},
		{"0.21.99", "3.15.0", false},
		{"0.22.0", "3.12.9", false},
		{"0.22.0", "3.15.0", true},
		{"0.23.4", "3.15.0", true},
		{"0.23.4", "3.16.0", false},
		{"0.23.5", "3.12.9", false},
		{"0.23.5", "3.16.0", true},
		{"0.100.0", "3.99.0", true},
		{"0.100.0", "4.0.0", true},
		{"0.100.0", "3.16.0rc1", false},
		{"0.100.0", "", false},
	} {
		if got := pythonPolicyForEIM(tc.eim).supports(tc.python); got != tc.want {
			t.Errorf("EIM %s supports Python %q = %v, want %v", tc.eim, tc.python, got, tc.want)
		}
	}
}

type fakeEIMSetup struct {
	toolchain   EIMToolchain
	eimVersion  string
	path        string
	registry    string
	venvVersion string
	python      string
	hostVersion string
	installFail bool
	removeFail  bool
	runFailure  string
	removed     int
	installed   int
	built       int
	beforeSmoke func(context.Context)
}

func newFakeEIMSetup(t *testing.T) *fakeEIMSetup {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture runs POSIX shell commands")
	}
	f := &fakeEIMSetup{
		toolchain:   EIMToolchain{Version: DefaultVersion, Target: "esp32p4", Preview: true},
		eimVersion:  "0.20.1",
		path:        filepath.Join(t.TempDir(), "esp-idf"),
		venvVersion: "3.13.18",
	}
	writeCoreFixture(t, f.path, map[string]string{
		"tools/idf.py": "",
		"examples/get-started/hello_world/CMakeLists.txt": "project(hello_world)",
	})
	configDir := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", configDir)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	stubExecCommandContext(t, func(ctx context.Context, name string, args ...string) *exec.Cmd {
		print := func(s string) *exec.Cmd {
			return exec.CommandContext(ctx, "/usr/bin/printf", "%s\n", s)
		}
		fail := func(message string) *exec.Cmd {
			return exec.CommandContext(ctx, "/bin/sh", "-c", "printf '%s\\n' \"$1\" >&2; exit 1", "stub", message)
		}
		if name != "eim" {
			if name == f.python {
				return exec.CommandContext(ctx, name, args...)
			}
			return fail("")
		}
		switch args[0] {
		case "--version":
			return print("eim " + f.eimVersion)
		case "--locale":
			if len(args) != 3 || args[1] != "en" || args[2] != "list" {
				t.Fatalf("unexpected eim args %q", args)
			}
			return print(f.registry)
		case "install":
			if args[1] == "--help" {
				return print("--idf-tools")
			}
			f.installed++
			if len(args) != 13 || strings.Join(args[:9], " ") != "install -i v6.0.3 -n true -a false --idf-tools cmake,ninja" ||
				args[9] != "--tool-install-folder-name" || args[10] != filepath.Join(configDir, "esp-idf-tools") ||
				args[11] != "--python-env-folder-name" || !strings.HasPrefix(args[12], "wendy-eim-python-") {
				t.Fatalf("unexpected install args %q", args)
			}
			if f.installFail {
				return fail("fixture could not install")
			}
			f.registry = f.entry("ok")
			f.venvVersion = f.hostVersion
			return exec.CommandContext(ctx, "/bin/sh", "-c", "test \"$(python3 --version)\" = \"Python $1\"", "stub", f.hostVersion)
		case "remove":
			f.removed++
			if len(args) != 2 || args[1] != DefaultVersion {
				t.Fatalf("unexpected removal args %q", args)
			}
			if f.removeFail {
				return fail("fixture could not remove")
			}
			f.registry = "- v5.5.4 [ok] [/other]"
			return print("removed")
		case "run":
			if args[2] != DefaultVersion {
				t.Fatalf("unexpected run target %q", args[2])
			}
			command := args[1]
			if strings.HasSuffix(command, " build") {
				f.built++
				if f.beforeSmoke != nil {
					f.beforeSmoke(ctx)
				}
			}
			if f.runFailure != "" && strings.Contains(command, f.runFailure) {
				return fail("fixture tool unavailable")
			}
			switch {
			case strings.Contains(command, "WENDY_PYTHON"):
				return print(strings.Join([]string{"WENDY_PYTHON", filepath.Join(bin, "venv", "python"), f.venvVersion, f.python, f.path}, "\n"))
			case strings.Contains(command, "idf.py") && strings.HasSuffix(command, "--version"):
				return print("ESP-IDF v6.0.3")
			case command == "cmake --version":
				return print("cmake version 3.22.0")
			case command == "ninja --version", command == "riscv32-esp-elf-gcc --version":
				return print("1.0")
			case command == "idf.py --preview -DIDF_TARGET=esp32p4 build":
				return exec.CommandContext(ctx, "/bin/sh", "-c", "test -f CMakeLists.txt && test \"$IDF_COMPONENT_MANAGER\" = 0 && test \"$IDF_TARGET\" = esp32p4")
			}
		}
		t.Fatalf("unexpected command %s %q", name, args)
		return nil
	})
	return f
}

func (f *fakeEIMSetup) entry(status string) string {
	line := "- " + f.toolchain.Version
	if status != "" {
		line += " [" + status + "]"
	}
	return line + " [" + f.path + "]"
}

func (f *fakeEIMSetup) hostPython(t *testing.T, version string) {
	t.Helper()
	f.hostVersion = version
	f.python = filepath.Join(os.Getenv("PATH"), "python3")
	if err := os.WriteFile(f.python, []byte("#!/bin/sh\nprintf '%s\\n' 'Python "+version+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureEIMToolchainExisting(t *testing.T) {
	for _, test := range []struct {
		name, status, version, release, failure, want string
		missingCheckout                               bool
	}{
		{name: "old listing"},
		{name: "healthy", status: "ok"},
		{name: "pending", status: "in progress", want: "in progress"},
		{name: "failed", status: "failed", want: "failed"},
		{name: "missing checkout", missingCheckout: true, want: "missing tools/idf.py"},
		{name: "missing activation", failure: "WENDY_PYTHON", want: "activating ESP-IDF"},
		{name: "wrong Python", version: "3.9.6", want: "unsupported Python 3.9.6"},
		{name: "Python 3.15 is too new for EIM 0.19.0", version: "3.15.0", want: "EIM 0.19.0 requires stable Python 3.13.0 or newer and below 3.15.0"},
		{name: "Python 3.15 works with EIM 0.23.4", version: "3.15.0", release: "0.23.4"},
		{name: "Python 3.16 is too new for EIM 0.23.4", version: "3.16.0", release: "0.23.4", want: "EIM 0.23.4 requires stable Python 3.13.0 or newer and below 3.16.0"},
		{name: "Python 3.16 works with newer EIM", version: "3.16.0", release: "0.23.5"},
		{name: "missing compiler", failure: "riscv32-esp-elf-gcc", want: "fixture tool unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeEIMSetup(t)
			f.eimVersion = "0.19.0"
			if test.release != "" {
				f.eimVersion = test.release
			}
			f.registry = f.entry(test.status)
			f.runFailure = test.failure
			if test.version != "" {
				f.venvVersion = test.version
			}
			if test.missingCheckout {
				if err := os.Remove(filepath.Join(f.path, "tools", "idf.py")); err != nil {
					t.Fatal(err)
				}
			}
			err := EnsureEIMToolchain(context.Background(), f.toolchain, io.Discard)
			if test.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if broken, ok := err.(*BrokenEIMToolchainError); !ok || broken.Path != f.path || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("got %v, want broken installation containing %q", err, test.want)
			}
			if f.installed+f.removed+f.built != 0 {
				t.Fatal("verification changed or rebuilt an existing installation")
			}
		})
	}
}

func TestEnsureEIMToolchainProvisioning(t *testing.T) {
	for _, test := range []struct {
		name, host, release, failure, want string
		installCalls, builds               int
	}{
		{name: "missing host Python", want: "No usable Python"},
		{name: "old host Python", host: "3.9.6", want: "3.9.6"},
		{name: "Python 3.15 is too new for EIM 0.19.0", host: "3.15.0", release: "0.19.0", want: "EIM 0.19.0 requires stable Python 3.13.0 or newer and below 3.15.0"},
		{name: "Python 3.16 is too new for EIM 0.23.4", host: "3.16.0", release: "0.23.4", want: "EIM 0.23.4 requires stable Python 3.13.0 or newer and below 3.16.0"},
		{name: "Python 3.16 works with newer EIM", host: "3.16.0", release: "0.23.5", installCalls: 1, builds: 1},
		{name: "below minimum EIM", release: "0.12.0", want: "minimum supported stable version 0.19.0"},
		{name: "new EIM", host: "3.14.7", release: "0.100.0", installCalls: 1, builds: 1},
		{name: "prerelease EIM", release: "0.24.0-rc.1", want: "minimum supported stable version 0.19.0"},
		{name: "fresh install", host: "3.13.18", installCalls: 1, builds: 1},
		{name: "Python 3.14 install", host: "3.14.7", installCalls: 1, builds: 1},
		{name: "Python 3.15 with EIM 0.23.4", host: "3.15.0", release: "0.23.4", installCalls: 1, builds: 1},
		{name: "smoke test failure", host: "3.13.18", installCalls: 1, builds: 1, failure: " build", want: "building ESP-IDF hello_world"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeEIMSetup(t)
			if test.host != "" {
				f.hostPython(t, test.host)
			}
			if test.release != "" {
				f.eimVersion = test.release
			}
			f.runFailure = test.failure
			err := EnsureEIMToolchain(context.Background(), f.toolchain, io.Discard)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if f.removed != 0 || f.installed != test.installCalls || f.built != test.builds {
				t.Fatalf("remove/install/build calls = %d/%d/%d", f.removed, f.installed, f.built)
			}
		})
	}
}

type recordedEIMProgress struct {
	strings.Builder
	runs   int
	clears int
	env    []string // of the last command
}

func (p *recordedEIMProgress) ClearProgress() { p.clears++ }

func (p *recordedEIMProgress) StartStep(heading string) {
	fmt.Fprintln(p, heading)
}

func (p *recordedEIMProgress) Run(_ context.Context, cmd *exec.Cmd) error {
	p.runs++
	p.env = cmd.Env
	cmd.Stdout, cmd.Stderr = p, p
	return cmd.Run()
}

func TestEnsureEIMToolchainProgress(t *testing.T) {
	f := newFakeEIMSetup(t)
	f.hostPython(t, "3.13.18")
	var provision recordedEIMProgress
	if err := EnsureEIMToolchain(t.Context(), f.toolchain, &provision); err != nil {
		t.Fatal(err)
	}
	if provision.runs != 2 || !strings.HasPrefix(provision.String(), "Installing ESP-IDF toolchain...\n") {
		t.Fatalf("unexpected toolchain progress, %d streamed commands: %q", provision.runs, provision.String())
	}

	var reuse recordedEIMProgress
	if err := EnsureEIMToolchain(t.Context(), f.toolchain, &reuse); err != nil {
		t.Fatal(err)
	}
	if reuse.runs != 0 || reuse.Len() != 0 {
		t.Fatalf("unexpected toolchain setup for a reusable install: %q", reuse.String())
	}
}

func (f *fakeEIMSetup) smokeMarker() string {
	return eimSmokeMarker(filepath.Join(os.Getenv("WENDY_CONFIG_DIR"), "esp-idf-tools"), f.toolchain, f.path)
}

func (f *fakeEIMSetup) failInitialSmoke(t *testing.T) *BrokenEIMToolchainError {
	t.Helper()
	f.hostPython(t, "3.13.18")
	f.runFailure = " build"
	err := EnsureEIMToolchain(t.Context(), f.toolchain, io.Discard)
	var broken *BrokenEIMToolchainError
	if !errors.As(err, &broken) || broken.Path != f.path || !strings.Contains(err.Error(), "building ESP-IDF hello_world") {
		t.Fatalf("expected a smoke verification failure for %q, got %v", f.path, err)
	}
	if f.registry != f.entry("ok") {
		t.Fatalf("installation no longer registered: %q", f.registry)
	}
	if info, err := os.Stat(f.smokeMarker()); err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
		t.Fatalf("expected an empty pending marker, got %v, %v", info, err)
	}
	return broken
}

func TestEnsureEIMToolchainRetriesPendingSmokeBuild(t *testing.T) {
	f := newFakeEIMSetup(t)
	f.failInitialSmoke(t)
	if f.installed != 1 || f.built != 1 || f.removed != 0 {
		t.Fatalf("initial install/build/remove calls = %d/%d/%d", f.installed, f.built, f.removed)
	}
	f.runFailure = ""
	for _, invocation := range []string{"retry", "reuse"} {
		if err := EnsureEIMToolchain(t.Context(), f.toolchain, io.Discard); err != nil {
			t.Fatalf("%s: %v", invocation, err)
		}
		if _, err := os.Stat(f.smokeMarker()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: expected cleared pending marker, got %v", invocation, err)
		}
		if f.installed != 1 || f.built != 2 || f.removed != 0 {
			t.Fatalf("%s: install/build/remove calls = %d/%d/%d", invocation, f.installed, f.built, f.removed)
		}
	}
}

func TestEnsureEIMToolchainRetainsPendingSmokeBuildOnRepeatFailure(t *testing.T) {
	f := newFakeEIMSetup(t)
	f.failInitialSmoke(t)
	err := EnsureEIMToolchain(t.Context(), f.toolchain, io.Discard)
	var broken *BrokenEIMToolchainError
	if !errors.As(err, &broken) || f.installed != 1 || f.built != 2 || f.removed != 0 {
		t.Fatalf("retry = %v, install/build/remove calls = %d/%d/%d", err, f.installed, f.built, f.removed)
	}
	if _, err := os.Stat(f.smokeMarker()); err != nil {
		t.Fatalf("expected pending marker after repeat failure: %v", err)
	}
}

func TestReinstallEIMToolchainRechecksPendingSmokeBuild(t *testing.T) {
	for _, test := range []struct {
		name           string
		alreadyRetried bool
	}{
		{name: "passes during recovery"},
		{name: "passed while confirmation was open", alreadyRetried: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeEIMSetup(t)
			broken := f.failInitialSmoke(t)
			f.runFailure = ""
			if test.alreadyRetried {
				if err := EnsureEIMToolchain(t.Context(), f.toolchain, io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			if err := ReinstallEIMToolchain(t.Context(), broken, io.Discard); err != nil {
				t.Fatal(err)
			}
			if f.installed != 1 || f.built != 2 || f.removed != 0 {
				t.Fatalf("install/build/remove calls = %d/%d/%d", f.installed, f.built, f.removed)
			}
			if _, err := os.Stat(f.smokeMarker()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected cleared pending marker, got %v", err)
			}
		})
	}
}

func TestReinstallEIMToolchainAfterRepeatSmokeFailure(t *testing.T) {
	f := newFakeEIMSetup(t)
	broken := f.failInitialSmoke(t)
	// Allow the replacement toolchain to pass only after the existing checkout is removed.
	f.beforeSmoke = func(context.Context) {
		if f.removed == 1 {
			f.runFailure = ""
		}
	}
	if err := ReinstallEIMToolchain(t.Context(), broken, io.Discard); err != nil {
		t.Fatal(err)
	}
	if f.installed != 2 || f.built != 3 || f.removed != 1 {
		t.Fatalf("install/build/remove calls = %d/%d/%d", f.installed, f.built, f.removed)
	}
}

func TestReinstallEIMToolchainInterruptedSmoke(t *testing.T) {
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			f := newFakeEIMSetup(t)
			broken := f.failInitialSmoke(t)
			var ctx context.Context
			var cancel context.CancelFunc
			if want == context.DeadlineExceeded {
				ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
			} else {
				ctx, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			f.beforeSmoke = func(smokeCtx context.Context) {
				if want == context.Canceled {
					cancel()
				}
				<-smokeCtx.Done()
			}
			err := ReinstallEIMToolchain(ctx, broken, io.Discard)
			var stillBroken *BrokenEIMToolchainError
			if !errors.Is(err, want) || errors.As(err, &stillBroken) || f.built != 2 || f.removed != 0 {
				t.Fatalf("recovery = %v, build/remove calls = %d/%d", err, f.built, f.removed)
			}
			if _, err := os.Stat(f.smokeMarker()); err != nil {
				t.Fatalf("expected pending marker after interrupted smoke build: %v", err)
			}
		})
	}
}

func TestReinstallEIMToolchainInvalidSmokeMarker(t *testing.T) {
	f := newFakeEIMSetup(t)
	broken := f.failInitialSmoke(t)
	marker := f.smokeMarker()
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	err := ReinstallEIMToolchain(t.Context(), broken, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "marker is not a regular file") || f.removed != 0 {
		t.Fatalf("recovery = %v, remove calls = %d", err, f.removed)
	}
}

func TestReinstallEIMToolchainCannotClearSmokeMarker(t *testing.T) {
	f := newFakeEIMSetup(t)
	broken := f.failInitialSmoke(t)
	f.runFailure = ""
	marker := f.smokeMarker()
	f.beforeSmoke = func(context.Context) {
		// Make the marker impossible to remove after the smoke command succeeds.
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(marker, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(marker, "entry"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	err := ReinstallEIMToolchain(t.Context(), broken, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "clearing pending ESP-IDF smoke verification") || f.built != 2 || f.removed != 0 {
		t.Fatalf("recovery = %v, build/remove calls = %d/%d", err, f.built, f.removed)
	}
}

func TestEIMSmokeMarkerIdentity(t *testing.T) {
	dir := t.TempDir()
	checkout := filepath.Join(dir, "esp-idf")
	toolchain := EIMToolchain{Version: DefaultVersion, Target: "esp32p4", Preview: true}
	marker := eimSmokeMarker(dir, toolchain, checkout)
	for _, other := range []EIMToolchain{
		{Version: "v5.5.4", Target: toolchain.Target, Preview: toolchain.Preview},
		{Version: toolchain.Version, Target: "esp32s3", Preview: toolchain.Preview},
		{Version: toolchain.Version, Target: toolchain.Target, Preview: false},
	} {
		if eimSmokeMarker(dir, other, checkout) == marker {
			t.Errorf("toolchain %+v shares the marker for %+v", other, toolchain)
		}
	}
	if eimSmokeMarker(dir, toolchain, filepath.Join(dir, "another-checkout")) == marker {
		t.Error("different checkouts share a marker")
	}
	if eimSmokeMarker(dir, toolchain, checkout+string(filepath.Separator)+".") != marker {
		t.Error("equivalent checkout paths have different markers")
	}
}

func TestReinstallEIMToolchain(t *testing.T) {
	for _, test := range []struct {
		name, movedPath, host, eimVersion, want string
		removeFail, installFail                 bool
		removeCalls, installCalls, builds       int
	}{
		{name: "reinstall", host: "3.13.18", removeCalls: 1, installCalls: 1, builds: 1},
		{name: "check Python before removing", host: "3.9.6", want: "3.9.6"},
		{name: "check Python upper bound before removing", host: "3.16.0", eimVersion: "0.23.4", want: "EIM 0.23.4 requires stable Python 3.13.0 or newer and below 3.16.0"},
		{name: "check EIM before removing", host: "3.13.18", eimVersion: "0.12.0", want: "minimum supported stable version 0.19.0"},
		{name: "stop before removing different checkout", host: "3.13.18", movedPath: "/other", want: "installation changed"},
		{name: "remove failure", host: "3.13.18", removeFail: true, removeCalls: 1, want: "fixture could not remove"},
		{name: "install failure", host: "3.13.18", installFail: true, removeCalls: 1, installCalls: 1, want: "installing ESP-IDF"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFakeEIMSetup(t)
			f.hostPython(t, test.host)
			f.registry = f.entry("in progress")
			broken, ok := EnsureEIMToolchain(context.Background(), f.toolchain, io.Discard).(*BrokenEIMToolchainError)
			if !ok {
				t.Fatal("expected an in-progress installation error")
			}
			if test.movedPath != "" {
				f.registry = "- " + DefaultVersion + " [in progress] [" + test.movedPath + "]"
			}
			if test.eimVersion != "" {
				f.eimVersion = test.eimVersion
			}
			f.removeFail, f.installFail = test.removeFail, test.installFail
			err := ReinstallEIMToolchain(context.Background(), broken, io.Discard)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
			if f.removed != test.removeCalls || f.installed != test.installCalls || f.built != test.builds {
				t.Fatalf("remove/install/build calls = %d/%d/%d", f.removed, f.installed, f.built)
			}
		})
	}
}

func TestEIMPythonBeforePATH(t *testing.T) {
	f := newFakeEIMSetup(t)
	f.hostPython(t, "3.12.9")
	if _, _, err := eimPythonBeforePATH(context.Background(), []string{f.python}); err == nil || !strings.Contains(err.Error(), "before looking on PATH") {
		t.Fatalf("expected an upgrade error for the pinned 3.12 interpreter, got %v", err)
	}
	f.hostPython(t, "3.13.18")
	python, v, err := eimPythonBeforePATH(context.Background(), []string{f.python})
	if err != nil || python != f.python || v != "3.13.18" {
		t.Fatalf("got %s (%s), %v", python, v, err)
	}
}

func TestEIMFutureVersionedPythonOnPATH(t *testing.T) {
	f := newFakeEIMSetup(t)
	f.hostPython(t, "3.99.0")
	f.eimVersion = "0.23.5"
	named := filepath.Join(filepath.Dir(f.python), "python3.99")
	if err := os.Rename(f.python, named); err != nil {
		t.Fatal(err)
	}
	f.python = named
	if err := EnsureEIMToolchain(context.Background(), f.toolchain, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsPythonLauncher(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the launcher is a venv on Windows only")
	}
	python, err := exec.LookPath("python")
	if err == nil {
		err = exec.Command(python, "--version").Run()
	}
	if err != nil {
		t.Skip("no Python on PATH")
	}
	launcher, err := makePythonLauncher(t.Context(), python)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(launcher.dir)
	// EIM passes multi-line scripts, which a batch file cannot receive.
	output, err := exec.Command(filepath.Join(launcher.bin, "python3.exe"), "-c", "import sys\nprint(sys.version_info[0])").CombinedOutput()
	if err != nil || strings.TrimSpace(string(output)) != "3" {
		t.Fatalf("python3.exe of the launcher: %v\n%s", err, output)
	}
	output, err = exec.Command(python, "-c", "import os, sys; print(os.path.realpath(sys._base_executable))").CombinedOutput()
	if err != nil || !sameFile(strings.TrimSpace(string(output)), launcher.base) {
		t.Fatalf("launcher base %s, want the base of %s: %v\n%s", launcher.base, python, err, output)
	}
}
