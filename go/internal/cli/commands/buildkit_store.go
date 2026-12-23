package commands

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
)

// buildkitImageStoreArgs asks BuildKit's image exporter to commit a verification
// build directly to its worker's private image store and unpack it. Wendy does
// not use this store to run Mac applications; Apple container owns that role.
func buildkitImageStoreArgs(contextDir, dockerfileDir, dockerfileName, platform, imageName string, buildArgs map[string]string) []string {
	args := imagebuild.BuildkitFrontendArgs(contextDir, dockerfileDir, dockerfileName, platform, buildArgs)
	return append(args,
		"--output",
		"type=image,name="+imageName+",store=true,unpack=true,oci-mediatypes=true",
	)
}

// buildDockerProjectWithBuildkit runs a verification build in a
// containerd-backed BuildKit worker. VM bootstrap and lifecycle remain separate
// from solve semantics.
func buildDockerProjectWithBuildkit(ctx context.Context, dir, imageName, platform, dockerfile string, buildArgs map[string]string, streamOutput, logOutput io.Writer) error {
	dockerfileDir := dir
	dockerfileName := ""
	if dockerfile != "" {
		resolved, err := cliBuilder.ConfinedDockerfilePath(dir, dockerfile)
		if err != nil {
			return err
		}
		dockerfileDir = filepath.Dir(resolved)
		dockerfileName = filepath.Base(resolved)
	}
	if _, err := imagebuild.SortedValidatedBuildArgKeys(buildArgs); err != nil {
		return err
	}

	args, err := imagebuild.BuildkitCommandArgs(buildkitImageStoreArgs(
		dir, dockerfileDir, dockerfileName, platform, imageName, buildArgs,
	))
	if err != nil {
		return err
	}
	fmt.Fprintf(logOutput, "[buildkit] building into the worker image store: buildctl %s\n", strings.Join(imagebuild.RedactBuildctlArgsForLog(args), " "))

	cmd := imagebuild.LocalBuildkitCommandContext(ctx, "buildctl", args...)
	cmd.Dir = dir
	// BuildKit progress is written to stderr. Use the same writer for both
	// streams so the progress parser sees one ordered stream.
	cmd.Stdout = streamOutput
	cmd.Stderr = streamOutput
	if err := cmd.Run(); err != nil {
		return &imagebuild.ImageBuildFailedError{Err: fmt.Errorf("buildctl build (containerd image store) failed: %w", err)}
	}
	return nil
}
