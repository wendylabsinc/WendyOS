package buildpreflight

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
)

// Runtime describes a known Docker-compatible app and its bundled CLI.
type Runtime struct {
	Name        string
	App         string
	CLIPaths    []string
	CLILinkHint string
}

// Runtimes returns the supported runtime applications in detection order.
func Runtimes(hostOS string) []Runtime {
	switch hostOS {
	case "darwin":
		return []Runtime{
			{
				Name: "OrbStack",
				App:  "/Applications/OrbStack.app",
				CLIPaths: []string{
					"/Applications/OrbStack.app/Contents/MacOS/xbin/docker",
					"/Applications/OrbStack.app/Contents/Resources/bin/docker",
				},
				CLILinkHint: "install OrbStack's command-line tools or add its bundled docker CLI directory to PATH",
			},
			{
				Name: "Docker Desktop",
				App:  "/Applications/Docker.app",
				CLIPaths: []string{
					"/Applications/Docker.app/Contents/Resources/bin/docker",
				},
				CLILinkHint: "open Docker Desktop → Settings → Advanced → Command Line Tools and enable the Docker CLI symlink, or add /Applications/Docker.app/Contents/Resources/bin to PATH",
			},
			{
				Name: "Rancher Desktop",
				App:  "/Applications/Rancher Desktop.app",
				CLIPaths: []string{
					"/Applications/Rancher Desktop.app/Contents/Resources/resources/darwin/bin/docker",
				},
				CLILinkHint: "enable Rancher Desktop's Docker-compatible CLI integration or add its bundled docker CLI directory to PATH",
			},
		}

	case "windows":
		return []Runtime{
			{
				Name: "Docker Desktop",
				App:  `C:\Program Files\Docker\Docker\Docker Desktop.exe`,
				CLIPaths: []string{
					`C:\Program Files\Docker\Docker\resources\bin\docker.exe`,
				},
				CLILinkHint: `repair or reinstall Docker Desktop, or add C:\Program Files\Docker\Docker\resources\bin to PATH`,
			},
		}

	default:
		return nil
	}
}

// Docker holds host probes and optional interactive startup hooks.
// Install and Open return false if the caller declined the operation.
type Docker struct {
	HostOS                                string
	Runtimes                              []Runtime
	LookPath                              func(string) (string, error)
	Stat                                  func(string) (os.FileInfo, error)
	VersionOK                             func(context.Context) bool
	ProbeTimeout, PollInterval, ReadyWait time.Duration
	Install                               func(context.Context) (bool, error)
	Open                                  func(context.Context, Runtime) (bool, error)
	Log                                   func(string, ...any)
}

// DefaultDocker checks the local daemon without installing or opening apps.
func DefaultDocker() Docker {
	return Docker{
		HostOS:   runtime.GOOS,
		Runtimes: Runtimes(runtime.GOOS),
		LookPath: exec.LookPath,
		Stat:     os.Stat,
		VersionOK: func(ctx context.Context) bool {
			return buildprocess.Run(ctx, exec.CommandContext(ctx, "docker", "version")) == nil
		},
		ProbeTimeout: 10 * time.Second,
		PollInterval: 2 * time.Second,
		ReadyWait:    60 * time.Second,
	}
}

func (d Docker) log(format string, args ...any) {
	if d.Log != nil {
		d.Log(format, args...)
	}
}

// EnsureDocker requires a responsive daemon. If a bundled CLI is found
// on a host lacking docker on PATH, its directory is added to process PATH.
func EnsureDocker(ctx context.Context) error { return DefaultDocker().Ensure(ctx) }

// wait polls until the daemon answers, for up to
// ReadyWait: (true, nil) once it does, (false, nil) when the wait
// ran out, ctx's error when the caller stopped. A probe that times out only
// means the daemon is still starting, so polling goes on.
func (d Docker) wait(ctx context.Context, name string) (bool, error) {
	deadline := time.Now().Add(d.ReadyWait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(d.PollInterval):
		}
		if ready, _ := d.Ready(ctx); ready {
			d.log("[docker] %s is ready\n", name)
			return true, nil
		}
	}
	return false, nil
}

// A GUI client that can start the runtime can wait for a daemon that
// is already waking up. A headless client gets a bounded error instead.
func (d Docker) answering(ctx context.Context) (bool, error) {
	ready, err := d.Ready(ctx)
	if ready || err == nil || ctx.Err() != nil || d.Open == nil {
		return ready, err
	}
	d.log("[docker] Docker is not responding yet; waiting up to %s for it to start...\n", d.ReadyWait)
	if ok, waitErr := d.wait(ctx, "Docker"); ok || waitErr != nil {
		return ok, waitErr
	}
	return false, unavailablef("docker daemon is not responding (no answer to `docker version` after waiting %s) — restart Docker and try again", d.ReadyWait)
}

// Ready probes the daemon once, bounded by
// ProbeTimeout: (true, nil) when it answers, (false, nil) when it
// is not running (a stopped daemon refuses the connection and fails fast),
// ctx's error when the caller stopped (Ctrl-C), and a "not responding" error
// when the probe ran out of time, i.e. a daemon that is there but hung.
func (d Docker) Ready(ctx context.Context) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, d.ProbeTimeout)
	defer cancel()
	if d.VersionOK(probeCtx) {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
		return false, unavailablef("docker daemon is not responding (no answer to `docker version` within %s) — restart Docker and try again", d.ProbeTimeout)
	}
	return false, nil
}

// Ensure checks daemon readiness and attempts bundled CLI discovery on
// macOS and Windows. Opening or installing apps requires explicit callbacks.
func (d Docker) Ensure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ready, err := d.answering(ctx); ready || err != nil {
		return err
	}

	_, cliErr := d.LookPath("docker")
	cliOnPath := cliErr == nil

	if d.HostOS == "darwin" {
		rt, hasRuntime := d.detect()
		if !cliOnPath {
			if !hasRuntime {
				if d.Install != nil {
					accepted, err := d.Install(ctx)
					if err != nil {
						return err
					}
					if !accepted {
						return unavailablef("Docker runtime app is not installed — install Docker Desktop, OrbStack, or Rancher Desktop")
					}
					rt, hasRuntime = d.detect()
				} else {
					return unavailablef("Docker runtime app is not installed and docker CLI is not on PATH — install Docker Desktop, OrbStack, or Rancher Desktop")
				}
			}

			if hasRuntime {
				if cliRuntime, cliPath, ok := d.addBundledCLI(); ok {
					rt = cliRuntime
					d.log("[docker] docker CLI is not on PATH; using %s's bundled CLI at %s. To avoid this message: %s.\n", rt.Name, cliPath, rt.CLILinkHint)
					cliOnPath = true
					if ready, err := d.answering(ctx); ready || err != nil {
						return err
					}
				} else {
					return dockerCLIMissingError(rt)
				}
			}
		}

		if !hasRuntime {
			return unavailablef("no supported Docker runtime app found — install Docker Desktop, OrbStack, or Rancher Desktop and try again")
		}
		if !cliOnPath {
			return dockerCLIMissingError(rt)
		}

		if d.Open == nil {
			return unavailablef("docker daemon is not running — start %s and try again", rt.Name)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		accepted, err := d.Open(ctx, rt)
		if err != nil {
			return err
		}
		if !accepted {
			return unavailablef("docker daemon is not running — please start %s and try again", rt.Name)
		}
		if ok, err := d.wait(ctx, rt.Name); ok || err != nil {
			return err
		}
		return unavailablef("docker daemon did not become ready within %s — %s may still be starting; please wait or start it manually", d.ReadyWait, rt.Name)
	}

	if d.HostOS == "windows" {
		rt, hasRuntime := d.detect()
		if !cliOnPath {
			if hasRuntime {
				if cliRuntime, cliPath, ok := d.addBundledCLI(); ok {
					rt = cliRuntime
					d.log("[docker] docker CLI is not on PATH; using %s's bundled CLI at %s. To avoid this message: %s.\n", rt.Name, cliPath, rt.CLILinkHint)
					cliOnPath = true
					if ready, err := d.answering(ctx); ready || err != nil {
						return err
					}
				} else {
					return dockerCLIMissingError(rt)
				}
			} else {
				return unavailablef("docker CLI is not on PATH — install Docker Desktop or add docker to PATH")
			}
		}
		if hasRuntime {
			return unavailablef("docker daemon is not running — please start %s before using wendy", rt.Name)
		}
	}

	if !cliOnPath {
		return unavailablef("docker CLI is not on PATH — install Docker or add docker to PATH")
	}
	return unavailablef("docker daemon is not running — please start Docker before using wendy")
}

func dockerCLIMissingError(rt Runtime) error {
	return unavailablef("%s is installed at %s, but docker CLI is not on PATH and Wendy could not find a bundled docker CLI. To fix: %s", rt.Name, rt.App, rt.CLILinkHint)
}

func (d Docker) addBundledCLI() (Runtime, string, bool) {
	for _, rt := range d.Runtimes {
		if !d.installed(rt) {
			continue
		}
		if cliPath, ok := d.addToPath(rt); ok {
			return rt, cliPath, true
		}
	}
	return Runtime{}, "", false
}

func (d Docker) addToPath(rt Runtime) (string, bool) {
	for _, cliPath := range rt.CLIPaths {
		info, err := d.Stat(cliPath)
		if err != nil || info.IsDir() {
			continue
		}
		dir := filepath.Dir(cliPath)
		if !slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir) {
			path := dir
			if existing := os.Getenv("PATH"); existing != "" {
				path += string(filepath.ListSeparator) + existing
			}
			if err := os.Setenv("PATH", path); err != nil {
				continue
			}
		}
		return cliPath, true
	}
	return "", false
}

func (d Docker) detect() (Runtime, bool) {
	for _, rt := range d.Runtimes {
		if d.installed(rt) {
			return rt, true
		}
	}
	return Runtime{}, false
}

func (d Docker) installed(rt Runtime) bool {
	_, err := d.Stat(rt.App)
	return err == nil
}
