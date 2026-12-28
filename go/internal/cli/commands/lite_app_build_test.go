package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/espidftoolchain"
	"github.com/wendylabsinc/wendy/go/internal/cli/litebuild"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// espIDFProvider builds ESP-IDF projects with build, given the number of the
// attempt.
type espIDFProvider struct {
	fakeProvider
	attempts int
	build    func(ctx context.Context, out espidftoolchain.CommandOutput, attempt int) error
}

func (p *espIDFProvider) SupportedBuildTypes() []string { return []string{"esp-idf"} }

func (p *espIDFProvider) BuildESPIDF(ctx context.Context, _ models.ExternalDevice, _, _ string, out espidftoolchain.CommandOutput) (*providers.BuiltApp, error) {
	p.attempts++
	if err := p.build(ctx, out, p.attempts); err != nil {
		return nil, err
	}
	return &providers.BuiltApp{ProviderKey: p.Key()}, nil
}

// runBuildScript runs script as a command of the native app build.
func runBuildScript(ctx context.Context, out espidftoolchain.CommandOutput, script string) error {
	out.StartStep("Building native app...")
	return out.Run(ctx, exec.CommandContext(ctx, "sh", "-c", script))
}

// useLiteBuildLogs gives the test its own configuration folder and returns
// the paths of the build logs in it.
func useLiteBuildLogs(t *testing.T) func() []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the builds run POSIX shell commands")
	}
	config := t.TempDir()
	t.Setenv("WENDY_CONFIG_DIR", config)
	return func() []string {
		t.Helper()
		logs, err := filepath.Glob(filepath.Join(config, "logs", "wendy-lite", "*.log"))
		if err != nil {
			t.Fatal(err)
		}
		return logs
	}
}

const (
	prepareHeading = "Preparing native app build...\n"
	buildHeadings  = prepareHeading + "Building native app...\n"
	compileScript  = "echo '[1/2] Building main.c'"
	failingScript  = compileScript + "; echo 'main.c:1:2: error: boom'; echo 'ninja failed' >&2; exit 1"
	failureReport  = "ninja failed\n\nerrors found in the log:\nmain.c:1:2: error: boom\n\n"
)

func TestProviderBuildLiteAppOutput(t *testing.T) {
	unsupported := &providers.AppRequirementsUnsupportedError{Missing: "native apps"}
	invalidConfig := errors.New("invalid sdkconfig")
	for _, tc := range []struct {
		name       string
		opts       runOptions
		build      func(ctx context.Context, out espidftoolchain.CommandOutput, attempt int) error
		wantErr    error // the exact error; nil with wantLog is any failure
		wantLog    string
		wantStdout string
		wantStderr string // without the line that names the log
	}{
		{
			name: "success",
			build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
				return runBuildScript(ctx, out, compileScript+"; echo warning >&2")
			},
			wantStdout: buildHeadings,
		},
		{
			name: "failure",
			build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
				return runBuildScript(ctx, out, failingScript)
			},
			wantLog:    "main.c:1:2: error: boom\n",
			wantStdout: buildHeadings,
			wantStderr: failureReport,
		},
		{
			name: "verbose failure",
			opts: runOptions{verbose: true},
			build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
				return runBuildScript(ctx, out, failingScript)
			},
			wantLog:    "main.c:1:2: error: boom\n",
			wantStdout: buildHeadings + "[1/2] Building main.c\nmain.c:1:2: error: boom\n",
			wantStderr: "ninja failed\n",
		},
		{
			name: "no command ran",
			build: func(context.Context, espidftoolchain.CommandOutput, int) error {
				return unsupported
			},
			wantErr:    unsupported,
			wantStdout: prepareHeading,
		},
		{
			name: "validation failed after heading",
			build: func(_ context.Context, out espidftoolchain.CommandOutput, _ int) error {
				out.StartStep("Building native app...")
				return invalidConfig
			},
			wantErr:    invalidConfig,
			wantStdout: buildHeadings,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := useLiteBuildLogs(t)
			p := &espIDFProvider{build: tc.build}
			var err error
			stdout, stderr := captureBoth(t, func() {
				_, err = providerBuild(t.Context(), p, models.ExternalDevice{}, t.TempDir(), "esp-idf", "test", tc.opts)
			})
			if tc.wantErr != nil && err != tc.wantErr || (err != nil) != (tc.wantErr != nil || tc.wantLog != "") {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			kept := logs()
			if tc.wantLog == "" {
				if len(kept) != 0 {
					t.Errorf("log kept: %q", kept)
				}
			} else {
				if len(kept) != 1 {
					t.Fatalf("logs = %q, want one", kept)
				}
				tc.wantStderr += liteBuildLogHint(kept[0]) + "\n"
				if log, err := os.ReadFile(kept[0]); err != nil || !strings.Contains(string(log), tc.wantLog) {
					t.Errorf("log = %q, %v", log, err)
				}
			}
			if stdout != tc.wantStdout || stderr != tc.wantStderr {
				t.Errorf("stdout = %q, stderr = %q, want %q and %q", stdout, stderr, tc.wantStdout, tc.wantStderr)
			}
		})
	}
}

// A project change that the user refuses is not a failed build, even after
// commands ran.
func TestProviderBuildLiteAppDeclinedRepair(t *testing.T) {
	logs := useLiteBuildLogs(t)
	prompts := stubLiteRepairs(t, true, func(string) bool { return false }, nil)
	p := &espIDFProvider{build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
		if err := runBuildScript(ctx, out, compileScript); err != nil {
			return err
		}
		return &providers.LiteAppDefaultsError{Status: litebuild.AppDefaultsStatus{State: litebuild.AppDefaultsMissing}, Version: testLiteVersion, Profile: testLiteProfile, Target: "esp32c61"}
	}}
	var err error
	_, stderr := captureBoth(t, func() {
		_, err = providerBuild(t.Context(), p, models.ExternalDevice{}, t.TempDir(), "esp-idf", "test", runOptions{})
	})
	if err != ErrUserCancelled || len(*prompts) != 1 {
		t.Fatalf("error = %v, prompts = %q", err, *prompts)
	}
	if kept := logs(); len(kept) != 0 || strings.Contains(stderr, "full log") {
		t.Errorf("logs = %q, stderr = %q", kept, stderr)
	}
}

// One log holds the build, the commands of its repairs and the retries.
func TestProviderBuildLiteAppRepairSharesLog(t *testing.T) {
	logs := useLiteBuildLogs(t)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "eim"), []byte("#!/bin/sh\necho \"cleaning with $2\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	toolchain, err := espidftoolchain.LoadProjectToolchain(dir, "esp32c6")
	if err != nil {
		t.Fatal(err)
	}
	p := &espIDFProvider{build: func(ctx context.Context, out espidftoolchain.CommandOutput, attempt int) error {
		if attempt == 1 {
			toolchain.UseOutput(out)
			return &providers.IDFVersionChangedError{Configured: "v5.5", Version: "v6.0.3", Toolchain: toolchain}
		}
		return runBuildScript(ctx, out, failingScript)
	}}
	stdout, stderr := captureBoth(t, func() {
		_, err = providerBuild(t.Context(), p, models.ExternalDevice{}, dir, "esp-idf", "test", runOptions{yes: true})
	})
	kept := logs()
	if err == nil || p.attempts != 2 || len(kept) != 1 {
		t.Fatalf("error = %v, attempts = %d, logs = %q", err, p.attempts, kept)
	}
	if stdout != buildHeadings || !strings.HasSuffix(stderr, failureReport+liteBuildLogHint(kept[0])+"\n") {
		t.Errorf("stdout = %q, stderr = %q", stdout, stderr)
	}
	log, err := os.ReadFile(kept[0])
	want := "Running in ESP-IDF v6.0.3: idf.py fullclean\ncleaning with idf.py fullclean\nBuilding native app...\n"
	// The streams of the failed build can be drained in either order.
	if err != nil || !strings.HasPrefix(string(log), want) || !strings.Contains(string(log), "[1/2] Building main.c\n") {
		t.Errorf("log = %q, %v, want the prefix %q", log, err, want)
	}
}

// waitForever is a build command that cancel stops once it runs.
func waitForever(ctx context.Context, out espidftoolchain.CommandOutput, cancel func()) error {
	out.StartStep("Building native app...")
	ready := filepath.Join(os.Getenv("WENDY_CONFIG_DIR"), "ready")
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return out.Run(ctx, exec.CommandContext(ctx, "sh", "-c", fmt.Sprintf("echo compiling; : > '%s'; exec sleep 30", ready)))
}

func TestRunInterruptedLiteAppBuildNamesLog(t *testing.T) {
	for _, tc := range []struct {
		signal    os.Signal
		cancelled bool
	}{
		{os.Interrupt, true},
		{syscall.SIGTERM, false},
	} {
		t.Run(tc.signal.String(), func(t *testing.T) {
			logs := useLiteBuildLogs(t)
			signals := make(chan os.Signal, 1)
			p := &espIDFProvider{build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
				return waitForever(ctx, out, func() { signals <- tc.signal })
			}}
			var err error
			_, stderr := captureBoth(t, func() {
				err = runWithInterruptChannel(t.Context(), signals, func(ctx context.Context) error {
					_, err := providerBuild(ctx, p, models.ExternalDevice{}, t.TempDir(), "esp-idf", "test", runOptions{})
					return err
				})
			})
			if errors.Is(err, ErrUserCancelled) != tc.cancelled || (ErrorClass(err) == "terminated") == tc.cancelled {
				t.Fatalf("error = %v (class %q)", err, ErrorClass(err))
			}
			kept := logs()
			if len(kept) != 1 || stderr != "Operation interrupted\n"+liteBuildLogHint(kept[0])+"\n" {
				t.Fatalf("logs = %q, stderr = %q", kept, stderr)
			}
		})
	}
}

// Each change saved during a build stops it: these logs would pile up.
func TestReplacedWatchLiteAppBuildKeepsNoLog(t *testing.T) {
	logs := useLiteBuildLogs(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &espIDFProvider{build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
		return waitForever(ctx, out, cancel)
	}}
	var err error
	_, stderr := captureBoth(t, func() {
		_, err = providerBuild(ctx, p, models.ExternalDevice{}, t.TempDir(), "esp-idf", "test", withWatchInvariants(runOptions{}))
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want a cancellation", err)
	}
	if kept := logs(); len(kept) != 0 || stderr != "" {
		t.Fatalf("logs = %q, stderr = %q", kept, stderr)
	}
}

func TestWatchLiteAppHeadingsPerBuild(t *testing.T) {
	useLiteBuildLogs(t)
	dir := t.TempDir()
	opts := withWatchInvariants(runOptions{quietBuild: true})
	p := &espIDFProvider{build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
		return runBuildScript(ctx, out, compileScript)
	}}
	stdout, _ := captureBoth(t, func() {
		for range 2 {
			if _, err := providerBuild(t.Context(), p, models.ExternalDevice{}, dir, "esp-idf", "test", opts); err != nil {
				t.Fatal(err)
			}
		}
	})
	if stdout != buildHeadings+buildHeadings {
		t.Errorf("expected one pair of headings per watch build, got %q", stdout)
	}
}

func TestESPIDFCommandsVerbose(t *testing.T) {
	for _, args := range [][]string{{"build"}, {"run", "--deploy"}} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s verbose=%t", args[0], verbose), func(t *testing.T) {
				logs := useLiteBuildLogs(t)
				chdirTo(t, t.TempDir())
				restoreDeviceGlobals(t)
				t.Setenv("WENDY_ANALYTICS", "false")
				t.Setenv("WENDY_NO_UPDATE_CHECK", "1")
				t.Setenv("WENDY_AGENT_SOCKET", "")
				writeLiteProject(t, ".", map[string]string{
					"sdkconfig.defaults": "",
					"wendy.json":         `{"appId":"sh.wendy.test","platform":"wendy-lite"}`,
				})
				p := &espIDFProvider{fakeProvider: fakeProvider{key: "wendy-lite"}, build: func(ctx context.Context, out espidftoolchain.CommandOutput, _ int) error {
					return runBuildScript(ctx, out, compileScript)
				}}
				oldFind := findDeviceByIDFn
				t.Cleanup(func() { findDeviceByIDFn = oldFind })
				findDeviceByIDFn = func(_ context.Context, id string) *SelectedDevice {
					return &SelectedDevice{External: &models.ExternalDevice{ID: id, ProviderKey: "wendy-lite"}, Provider: p}
				}

				args := append([]string{"--device", "wendy-lite:fixture"}, args...)
				want := buildHeadings
				if verbose {
					args = append(args, "--verbose")
					want += "[1/2] Building main.c\n"
				}
				cmd := NewRootCmd()
				cmd.SetArgs(args)
				var err error
				stdout, stderr := captureBoth(t, func() { err = cmd.Execute() })
				if err != nil || p.attempts != 1 {
					t.Fatalf("builds = %d, error = %v, stderr = %q", p.attempts, err, stderr)
				}
				if !strings.Contains(stderr, cliStyle.Render("Building with "+p.DisplayName()+" provider...")) {
					t.Errorf("missing provider status in stderr: %q", stderr)
				}
				if stdout != want || len(logs()) != 0 {
					t.Fatalf("stdout = %q, want %q; logs = %q", stdout, want, logs())
				}
			})
		}
	}
}

func TestWatchVerbose(t *testing.T) {
	for _, args := range [][]string{{"watch"}, {"run", "--watch"}} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s verbose=%t", args[0], verbose), func(t *testing.T) {
				useLiteBuildLogs(t)
				restoreDeviceGlobals(t)
				t.Setenv("WENDY_ANALYTICS", "false")
				t.Setenv("WENDY_NO_UPDATE_CHECK", "1")
				t.Setenv("WENDY_AGENT_SOCKET", "")
				oldFind, oldRun := findDeviceByIDFn, watchRunCommand
				t.Cleanup(func() { findDeviceByIDFn, watchRunCommand = oldFind, oldRun })
				findDeviceByIDFn = func(_ context.Context, id string) *SelectedDevice {
					return &SelectedDevice{External: &models.ExternalDevice{ID: id, ProviderKey: "wendy-lite"}, Provider: &fakeProvider{key: "wendy-lite"}}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				deploys := make(chan runOptions, 1)
				watchRunCommand = func(_ context.Context, opts runOptions) error {
					deploys <- opts
					cancel()
					return nil
				}
				args := append([]string{"--device", "wendy-lite:fixture"}, args...)
				args = append(args, "--detach", "--prefix", t.TempDir())
				if verbose {
					args = append(args, "--verbose")
				}
				cmd := NewRootCmd()
				cmd.SetArgs(args)
				var err error
				_, stderr := captureBoth(t, func() { err = cmd.ExecuteContext(ctx) })
				select {
				case opts := <-deploys:
					if opts.verbose != verbose || opts.quietBuild == verbose {
						t.Fatalf("verbose = %t, quietBuild = %t", opts.verbose, opts.quietBuild)
					}
				default:
					t.Fatalf("no deploy: %v, %s", err, stderr)
				}
			})
		}
	}
}
