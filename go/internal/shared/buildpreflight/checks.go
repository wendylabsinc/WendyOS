package buildpreflight

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
	"github.com/wendylabsinc/wendy/go/internal/shared/diskimage"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Probes describes the build host. Start with DefaultProbes and override
// the host probes if a caller already provides its own diagnostics.
type Probes struct {
	GOOS, GOARCH   string
	AvailableBytes func(string) (int64, bool)
	DockerRoot     string
	LookPath       func(string) (string, error)
	Run            func(context.Context, string, ...string) error
	ProbeTimeout   time.Duration
	Warn           func(free int64, path string)
}

// DefaultProbes uses local, read-only probes with no terminal output.
func DefaultProbes() Probes {
	return Probes{
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		AvailableBytes: diskimage.AvailableBytes,
		DockerRoot:     "/var/lib/docker",
		LookPath:       exec.LookPath,
		ProbeTimeout:   3 * time.Second,
		Run: func(ctx context.Context, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.WaitDelay = 250 * time.Millisecond
			return buildprocess.Run(ctx, cmd)
		},
	}
}

// Failure aggregates independent prerequisites and preserves all causes.
type Failure struct{ Causes []error }

func (e *Failure) Error() string {
	var b strings.Builder
	b.WriteString("build prerequisites need attention:")
	for _, cause := range e.Causes {
		fmt.Fprintf(&b, "\n  - %s", cause)
	}
	return b.String()
}
func (e *Failure) Unwrap() []error { return e.Causes }

func result(failures []error) error {
	if len(failures) == 0 {
		return nil
	}
	return &Failure{Causes: failures}
}

// CheckImage checks prerequisites without starting a runtime.
func CheckImage(ctx context.Context, builder string, device *agentpb.GetAgentVersionResponse) error {
	return DefaultProbes().CheckImage(ctx, builder, device)
}

// CheckImage checks both disks and the Buildx plugin for Docker builds.
func (p Probes) CheckImage(ctx context.Context, builder string, device *agentpb.GetAgentVersionResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	failures := p.diskFailures(p.ImageDirs(), device)
	resolved, err := ResolveWithLookup(builder, p.LookPath)
	// Auto-selected Apple/BuildKit and remote builders retain their own checks.
	// An absent Docker CLI can still be installed by the existing interactive
	// Docker setup, so do not turn that recoverable state into a new refusal.
	if err == nil && resolved == DockerBuilder &&
		(Explicit(builder) || !AutoApple(p.GOOS, p.GOARCH)) {
		if docker, err := p.LookPath("docker"); err == nil {
			probe, cancel := context.WithTimeout(ctx, p.ProbeTimeout)
			err := p.Run(probe, docker, "buildx", "version")
			timedOut := probe.Err() != nil
			cancel()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A probe that ran out of time proves nothing about Buildx. Let
			// the build go ahead; if Buildx really is missing, the build's own
			// failure explains it.
			if err != nil && !timedOut {
				failures = append(failures, unavailablef("%w; wendy builds images with it", ErrBuildxMissing))
			}
		}
	}

	return result(failures)
}

// CheckToolchain checks the project, cache and device disks for a native build.
func CheckToolchain(ctx context.Context, cwd string, device *agentpb.GetAgentVersionResponse) error {
	return DefaultProbes().CheckToolchain(ctx, cwd, device)
}

// CheckToolchain performs disk checks only. Swift and Xcode need no image builder.
func (p Probes) CheckToolchain(ctx context.Context, cwd string, device *agentpb.GetAgentVersionResponse) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return result(p.diskFailures(ToolchainDirs(cwd), device))
}

func (p Probes) diskFailures(localDirs []string, device *agentpb.GetAgentVersionResponse) []error {
	var failures []error
	for _, err := range []error{p.CheckLocalSpace(localDirs), CheckDeviceSpace(device)} {
		if err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}
