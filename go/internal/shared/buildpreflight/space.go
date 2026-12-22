package buildpreflight

import (
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/remotebuild"
)

// SpaceError identifies which disk failed the build prerequisites.
type SpaceError struct {
	Device         bool
	Path           string
	Free, Required int64
}

func (e *SpaceError) Is(target error) bool { return target == ErrDiskSpaceLow }
func (e *SpaceError) Error() string {
	free, required := remotebuild.FormatBytes(uint64(e.Free)), remotebuild.FormatBytes(uint64(e.Required))
	if e.Device {
		return fmt.Sprintf("not enough free disk space on the device: %s free on %s, where it keeps container images, and a deploy needs at least %s", free, e.Path, required)
	}
	return fmt.Sprintf("not enough free disk space to build: %s free on the disk holding %s, and a build needs at least %s", free, e.Path, required)
}

// A build on this computer that runs out of disk fails partway, after
// minutes of work, with whatever error the tool writing at that moment
// reports (WDY-4049). These floors apply to the disks a local build writes
// to, checked before it starts. A build host has its own, larger floors
// (buildkitRootMinFreeBytes), because there a full cache can fill the disk the
// device boots from.
const (
	// Below this, refuse: an image build, its exported copy and its cache
	// rarely fit.
	localBuildMinFreeBytes int64 = 3 << 30 // 3 GiB
	// Between the two, build but say so: small images fit, large ones may not.
	localBuildWarnFreeBytes int64 = 10 << 30 // 10 GiB
)

const deviceMinFreeBytes int64 = 512 << 20 // 512 MiB

// CheckLocalSpace checks the fullest known filesystem. Unknown free space
// does not prevent the build.
func (p Probes) CheckLocalSpace(dirs []string) error {
	fullest, free, known := "", int64(0), false
	for _, dir := range dirs {
		if avail, ok := p.AvailableBytes(dir); ok && (!known || avail < free) {
			fullest, free, known = dir, avail, true
		}
	}
	switch {
	case !known:
		return nil
	case free < localBuildMinFreeBytes:
		return &SpaceError{Path: fullest, Free: free, Required: localBuildMinFreeBytes}
	case free < localBuildWarnFreeBytes && p.Warn != nil:
		p.Warn(free, fullest)
	}
	return nil
}

// ImageDirs returns where an image build on this computer writes:
// Wendy's cache, which holds the exported image and the build cache, and on
// Linux Docker's data directory, often a partition of its own. On macOS and
// Windows Docker keeps its data in a virtual disk under the user's home, so
// the cache directory's disk already covers it.
func (p Probes) ImageDirs() []string {
	var dirs []string
	if cache, err := os.UserCacheDir(); err == nil {
		dirs = append(dirs, cache)
	}
	if p.GOOS == "linux" {
		if _, err := os.Stat(p.DockerRoot); err == nil {
			dirs = append(dirs, p.DockerRoot)
		}
	}
	return dirs
}

// ToolchainDirs returns where a Swift or Xcode build on this
// computer writes: its output goes into the project, and toolchain caches
// under the user's home.
func ToolchainDirs(projectDir string) []string {
	dirs := []string{projectDir}
	if cache, err := os.UserCacheDir(); err == nil {
		dirs = append(dirs, cache)
	}
	return dirs
}

// DeviceStorage reads the container filesystem reported by the agent.
// The root filesystem is not a substitute on devices with separate /data.
func DeviceStorage(resp *agentpb.GetAgentVersionResponse) (free int64, mount string, ok bool) {
	p := resp.GetContainerStorage()
	if p == nil || p.GetTotalBytes() <= 0 || p.GetUsedBytes() < 0 || p.GetUsedBytes() > p.GetTotalBytes() {
		return 0, "", false
	}
	mount = p.GetMountpoint()
	if mount == "" {
		mount = "the disk that holds container images"
	}
	return p.GetTotalBytes() - p.GetUsedBytes(), mount, true
}

// CheckDeviceSpace rejects only devices too full for even a small delta.
// Once the missing layers are known, deployment checks the actual image.
func CheckDeviceSpace(resp *agentpb.GetAgentVersionResponse) error {
	free, mount, ok := DeviceStorage(resp)
	if !ok || free >= deviceMinFreeBytes {
		return nil
	}
	return &SpaceError{Device: true, Path: mount, Free: free, Required: deviceMinFreeBytes}
}
