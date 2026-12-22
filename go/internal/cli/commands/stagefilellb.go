package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	stagefilesolve "github.com/wendylabsinc/wendy/go/internal/stagefile/solve"
)

func maybeBuildStagefileLLBToDocker(ctx context.Context, dir, dockerfile, imageName, platform, builder string) (bool, error) {
	plan, ok, err := cliBuilder.DirectStagefileLLBPlan(ctx, dir, dockerfile, builder)
	if err != nil || !ok {
		return ok, err
	}
	if builder == imagebuild.ImageBuilderBuildkit {
		return true, fmt.Errorf("`wendy build --stagefile-backend=llb` needs Docker to load the completed image; use --builder=docker, or use `wendy run` for an on-device BuildKit build")
	}
	tmp, err := os.CreateTemp("", "wendy-stagefile-*.docker.tar")
	if err != nil {
		return true, err
	}
	tarPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tarPath)
		return true, err
	}
	_ = os.Remove(tarPath)
	defer os.Remove(tarPath)

	err = runBuildWithProgress(ctx, "Building Stagefile with direct LLB...", dumpRawAlways, func(buildCtx context.Context, stream, _ io.Writer) error {
		return cliBuilder.SolveStagefileLLB(buildCtx, dir, platform, builder, plan, stagefilesolve.Output{
			DockerTarPath: tarPath, ImageRef: imageName,
		}, stream)
	})
	if err != nil {
		return true, err
	}
	load := exec.CommandContext(ctx, "docker", "load", "--input", tarPath)
	load.Stdout = os.Stdout
	load.Stderr = os.Stderr
	if err := load.Run(); err != nil {
		return true, fmt.Errorf("loading direct LLB image into Docker: %w", err)
	}
	cliSuccess("Build completed successfully.")
	return true, nil
}
