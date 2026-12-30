// Package simulator provides local VM lifecycle operations and verified access to robot scenes.
package simulator

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Backend separates VM lifecycle calls from host-specific provisioning and runtime startup.
type Backend struct {
	Start       func(context.Context, string) (*Info, error)
	List        func(context.Context) ([]Info, error)
	Create      func(context.Context, CreateOptions) (*Info, error)
	Stop        func(context.Context, string, bool, time.Duration) (*Info, error)
	Delete      func(context.Context, string) error
	Viewer      func(context.Context, string) (*Viewer, error)
	UpdateAgent func(context.Context, string) (*AgentUpdate, error)
}

type AgentUpdate struct {
	Name               string `json:"name"`
	Device             string `json:"device"`
	Version            string `json:"version"`
	Updated            bool   `json:"updated"`
	CapabilityVerified bool   `json:"capability_verified"`
}

type Viewer struct {
	Name    string `json:"name"`
	Profile string `json:"profile"`
	URL     string `json:"url"`
	Ready   bool   `json:"ready"`
	Healthy bool   `json:"healthy"`
	Mode    string `json:"mode"`
}

type Info struct {
	Name      string `json:"name"`
	Device    string `json:"device"`
	State     string `json:"state"`
	Profile   string `json:"profile,omitempty"`
	Arch      string `json:"arch,omitempty"`
	Version   string `json:"version,omitempty"`
	Source    string `json:"source,omitempty"`
	DiskBytes int64  `json:"disk_bytes,omitempty"`
	Address   string `json:"address,omitempty"`
	Error     string `json:"error,omitempty"`
}

type CreateOptions struct {
	// Version is the WendyOS version to download, or for a Wendy Lite
	// profile the Wendy Lite version, branch or commit to build.
	Name, Profile, Image, Version string
	// Nightly builds the latest Wendy Lite nightly. Only the CLI sets it.
	Nightly bool
	// Arch is the guest architecture, arm64 or amd64; empty uses the host's
	// default, and ARM64 for a local image.
	Arch    string
	DiskGiB int
}

var simulatorVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

// liteSimulatorVersionPattern also accepts the slashes of a branch name.
var liteSimulatorVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+/-]{0,127}$`)

func (o CreateOptions) Validate() error {
	if err := vm.ValidName(o.Name); err != nil {
		return err
	}
	if !vm.IsLiteProfile(o.Profile) && o.Profile != "generic" && o.Profile != "go2" && o.Profile != "g1" && o.Profile != "rosmaster-r2" && o.Profile != "so101" {
		return fmt.Errorf("profile must be generic, go2, g1, so101, rosmaster-r2, wendy-lite or wendy-lite-native")
	}
	if o.DiskGiB < 1 || o.DiskGiB > 1024 {
		return fmt.Errorf("disk_gib must be an integer in 1..1024")
	}
	if o.Image != "" && o.Version != "" {
		return fmt.Errorf("image and version cannot be combined")
	}
	if o.Nightly && (o.Image != "" || o.Version != "") {
		return fmt.Errorf("nightly cannot be combined with image or version")
	}
	if o.Nightly && !vm.IsLiteProfile(o.Profile) {
		return fmt.Errorf("nightly applies to wendy-lite and wendy-lite-native")
	}
	if len(o.Image) > 4096 {
		return fmt.Errorf("image path exceeds 4096 bytes")
	}
	if o.Arch != "" && o.Arch != "arm64" && o.Arch != "amd64" {
		return fmt.Errorf("arch must be arm64 or amd64")
	}
	if o.Arch != "" && vm.IsLiteProfile(o.Profile) {
		return fmt.Errorf("arch applies to WendyOS simulators; %s runs ESP32-C6 firmware", o.Profile)
	}
	if o.Version != "" && vm.IsLiteProfile(o.Profile) {
		if !liteSimulatorVersionPattern.MatchString(o.Version) {
			return fmt.Errorf("version must be a Wendy Lite version, branch or commit of at most 128 letters, digits, dots, dashes, underscores, plus signs or slashes")
		}
	} else if o.Version != "" && !simulatorVersionPattern.MatchString(o.Version) {
		return fmt.Errorf("version must be a release tag of at most 128 letters, digits, dots, dashes, underscores or plus signs")
	}
	return nil
}
