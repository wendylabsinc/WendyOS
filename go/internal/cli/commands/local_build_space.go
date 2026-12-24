package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
)

var (
	localBuildDiskAvail = diskAvailBytes
	// dockerDataRoot is Docker Engine's default data directory on Linux.
	dockerDataRoot = "/var/lib/docker"
)

const wendyCacheClearStep = "Run `wendy cache clear` to delete Wendy's cached builds and downloads."

func buildProbes() buildpreflight.Probes {
	p := buildpreflight.DefaultProbes()
	p.GOOS, p.GOARCH = imagebuild.ImageBuilderHostGOOS(), imagebuild.ImageBuilderHostGOARCH()
	p.AvailableBytes, p.DockerRoot = localBuildDiskAvail, dockerDataRoot
	p.Warn = func(free int64, path string) {
		cliNotice("Warning: only %s free on the disk holding %s; a large build may run out of space.", humanBytes(uint64(free)), path)
	}
	return p
}
func checkLocalBuildSpace(dirs, steps []string) error {
	return buildSpaceError(buildProbes().CheckLocalSpace(dirs), steps)
}
func imageBuildSpaceDirs() []string { return buildProbes().ImageDirs() }
func toolchainBuildSpaceDirs(projectDir string) []string {
	return buildpreflight.ToolchainDirs(projectDir)
}

// imageBuildSpaceSteps returns the fixes offered when an image build is
// refused for disk space: pruning Docker when Docker does the build, clearing
// Wendy's cache, and building on another device where the project allows it.
func imageBuildSpaceSteps(builder string, buildHost bool) []string {
	var steps []string
	if b, err := resolveOCIExportBuilder(builder); err != nil || b == imagebuild.ImageBuilderDocker {
		steps = append(steps, "Run `docker system prune` to delete Docker data nothing uses: stopped containers, dangling images and build cache.")
	}
	steps = append(steps, wendyCacheClearStep)
	if buildHost {
		steps = append(steps, "Or build on another WendyOS device: wendy run --build-host")
	}
	return steps
}
