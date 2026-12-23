// Package buildpreflight checks local build prerequisites and prepares
// container runtimes. Callers own presentation, prompting and remediation.
package buildpreflight

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	DockerBuilder   = "docker"
	AppleBuilder    = "apple-container"
	BuildkitBuilder = "buildkit"
)

var (
	ErrBuilderUnavailable = errors.New("builder unavailable")
	ErrBuildxMissing      = errors.New("Docker Buildx is not installed")
	ErrDiskSpaceLow       = errors.New("not enough disk space")
	ErrInvalidBuilder     = errors.New("invalid builder")
)

type unavailable struct{ error }

func (e unavailable) Unwrap() error                 { return e.error }
func (e unavailable) Is(target error) bool          { return target == ErrBuilderUnavailable }
func unavailablef(format string, args ...any) error { return unavailable{fmt.Errorf(format, args...)} }

// DockerCLIAvailable checks the client without requiring a running daemon.
func DockerCLIAvailable(ctx context.Context) bool {
	return exec.CommandContext(ctx, "docker", "--version").Run() == nil
}

// NormalizeBuilder validates an explicit selection and defaults to Docker.
func NormalizeBuilder(builder string) (string, error) {
	switch name := strings.ToLower(strings.TrimSpace(builder)); name {
	case "":
		return DockerBuilder, nil
	case DockerBuilder, AppleBuilder, BuildkitBuilder:
		return name, nil
	default:
		return "", fmt.Errorf("%w %q: must be one of docker, apple-container, or buildkit", ErrInvalidBuilder, builder)
	}
}

// Explicit reports whether the caller selected a builder.
func Explicit(builder string) bool { return strings.TrimSpace(builder) != "" }

// AutoApple reports whether Apple Container is preferred for automatic builds.
func AutoApple(goos, goarch string) bool { return goos == "darwin" && goarch == "arm64" }

// ShouldUseBuildkit reports whether to default to BuildKit on a device
// where the Wendy agent is available and Docker is absent.
func ShouldUseBuildkit(lookPath func(string) (string, error)) bool {
	if os.Getenv("WENDY_AGENT_SOCKET") == "" {
		return false
	}
	_, err := lookPath("docker")
	return err != nil
}

// ResolveBuilder resolves the OCI export backend on this host.
func ResolveBuilder(builder string) (string, error) { return ResolveWithLookup(builder, exec.LookPath) }

// ResolveWithLookup is ResolveBuilder with a caller-provided executable lookup.
func ResolveWithLookup(builder string, lookPath func(string) (string, error)) (string, error) {
	if !Explicit(builder) && ShouldUseBuildkit(lookPath) {
		return BuildkitBuilder, nil
	}
	return NormalizeBuilder(builder)
}

// Prepare checks disk and Buildx prerequisites before any runtime startup.
// An explicit Apple selection starts the system if needed. Chunk exports
// using Docker require a responsive daemon before beginning the export.
// No GUI application is opened or installed.
func Prepare(ctx context.Context, builder string, device *agentpb.GetAgentVersionResponse, chunkDiff bool) error {
	if err := CheckImage(ctx, builder, device); err != nil {
		return err
	}
	if err := EnsureApple(ctx, builder); err != nil {
		return err
	}
	if chunkDiff {
		if b, err := ResolveBuilder(builder); err == nil && b == DockerBuilder {
			return EnsureDocker(ctx)
		}
	}
	return nil
}
