package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

var buildxProbeTimeout = doctorProbeTimeout

func checkRunBuildPrerequisites(ctx context.Context, builder string, buildHostOffered bool, device *agentpb.GetAgentVersionResponse, deps doctorDeps) error {
	p := buildProbes()
	p.LookPath, p.Run, p.ProbeTimeout = deps.lookPath, deps.run, buildxProbeTimeout
	err := p.CheckImage(ctx, builder, device)
	return runPreflightResult(ctx, err, imageBuildSpaceSteps(builder, buildHostOffered))
}

func checkToolchainBuildPrerequisites(ctx context.Context, cwd string, device *agentpb.GetAgentVersionResponse) error {
	return runPreflightResult(ctx, buildProbes().CheckToolchain(ctx, cwd, device), []string{wendyCacheClearStep})
}

// Attach CLI recovery steps and telemetry without losing independent failures.
func runPreflightResult(ctx context.Context, err error, localSteps []string) error {
	var blockers *buildpreflight.Failure
	if !errors.As(err, &blockers) {
		return err
	}
	activationStep(ctx, "build", map[string]string{"build_prerequisites": "false"})
	causes := make([]error, 0, len(blockers.Causes))
	for _, cause := range blockers.Causes {
		if errors.Is(cause, buildpreflight.ErrBuildxMissing) {
			cause = fmt.Errorf("%w; wendy builds images with it", imagebuild.BuildxNotInstalledError())
		} else {
			cause = buildSpaceError(cause, localSteps)
		}
		causes = append(causes, cause)
	}
	return &buildpreflight.Failure{Causes: causes}
}

func buildSpaceError(err error, steps []string) error {
	var low *buildpreflight.SpaceError
	if !errors.As(err, &low) {
		return err
	}
	if low.Device {
		steps = deviceSpaceSteps()
	}
	return withNextSteps(classifyCommandError(errDiskSpaceLow, err), steps...)
}
