// Package managedvm coordinates pinned virtual robot runtimes and local VM
// lifecycle operations. The host supplies boot, build and update adapters.
package managedvm

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	g1bundle "github.com/wendylabsinc/wendy/go/simulator/g1"
	go2bundle "github.com/wendylabsinc/wendy/go/simulator/go2"
	r2bundle "github.com/wendylabsinc/wendy/go/simulator/rosmaster_r2"
	so101bundle "github.com/wendylabsinc/wendy/go/simulator/so101"
)

const (
	Go2AppID         = "sh.wendy.simulator.go2"
	G1AppID          = "sh.wendy.simulator.g1"
	SO101AppID       = "sh.wendy.simulator.so101"
	so101ModelBundle = "so101-follower-a758567-v1"
	R2AppID          = "sh.wendy.simulator.rosmaster-r2"
	r2ModelBundle    = "r2-ackermann-kinematic-v1"
	Go2PolicyBundle  = "go2-moe-cts-164k-0.6715-v1"
	g1PolicyBundle   = "g1-29dof-velocity-v0-4960b847-v1"
)

// Runtime describes the pinned source and agent capabilities required by one robot model.
type Runtime struct {
	Name, AppID, AgentFeature, PolicyBundle, envPrefix string
	SourceDigest                                       func() string
	materialize                                        func(string) (string, error)
}

// RuntimeForKind resolves the embedded runtime for a supported profile.
func RuntimeForKind(kind string) (Runtime, error) {
	switch kind {
	case vm.RobotKindGo2:
		return Runtime{
			Name: "Unitree Go2", AppID: Go2AppID, AgentFeature: "go2-virtual-robot",
			PolicyBundle: Go2PolicyBundle, envPrefix: "GO2_",
			SourceDigest: go2bundle.SourceDigest, materialize: go2bundle.Materialize,
		}, nil
	case vm.RobotKindG1:
		return Runtime{
			Name: "Unitree G1", AppID: G1AppID, AgentFeature: "g1-virtual-robot",
			PolicyBundle: g1PolicyBundle, envPrefix: "G1_",
			SourceDigest: g1bundle.SourceDigest, materialize: g1bundle.Materialize,
		}, nil
	case vm.RobotKindSO101:
		return Runtime{
			Name: "LeRobot SO-101 follower", AppID: SO101AppID, AgentFeature: "so101-virtual-robot",
			PolicyBundle: so101ModelBundle, envPrefix: "SO101_",
			SourceDigest: so101bundle.SourceDigest, materialize: so101bundle.Materialize,
		}, nil
	case vm.RobotKindRosmasterR2:
		return Runtime{
			Name: "Yahboom ROSMASTER R2", AppID: R2AppID, AgentFeature: "rosmaster-r2-virtual-robot",
			PolicyBundle: r2ModelBundle, envPrefix: "R2_",
			SourceDigest: r2bundle.SourceDigest, materialize: r2bundle.Materialize,
		}, nil
	default:
		return Runtime{}, fmt.Errorf("unsupported robot kind %q", kind)
	}
}

// Environment configures the selected sandbox from its stored profile.
func (r Runtime) Environment(name string, profile vm.RobotProfile) []string {
	return []string{r.envPrefix + "VM_NAME=" + name, r.envPrefix + "SOURCE_DIGEST=" + profile.SourceDigest,
		r.envPrefix + "WORLD=" + profile.World, r.envPrefix + "SEED=" + strconv.FormatUint(uint64(profile.Seed), 10),
		r.envPrefix + "VISUAL_DETAIL=" + profile.VisualDetail}
}

// ValidateSource checks a stored profile against the embedded robot bundle.
func ValidateSource(name string, profile vm.RobotProfile) error {
	runtime, err := RuntimeForKind(profile.Kind)
	if err != nil {
		return err
	}
	return runtime.validateSource(name, profile)
}

func (r Runtime) validateSource(name string, profile vm.RobotProfile) error {
	if profile.SourceDigest != r.SourceDigest() {
		return &SourceMismatchError{Name: name, RuntimeName: r.Name}
	}
	return nil
}

type SourceMismatchError struct {
	Name, RuntimeName string
}

func (e *SourceMismatchError) Error() string {
	return fmt.Sprintf("VM %q pins a different %s runtime source; use 'wendy vm robot update %s' to apply this CLI's runtime", e.Name, e.RuntimeName, e.Name)
}

type AgentCapabilityError struct {
	Name    string
	Runtime Runtime
	Info    *agentpb.GetAgentVersionResponse
}

func (e *AgentCapabilityError) Error() string {
	return fmt.Sprintf("VM %q agent %q lacks %s support. Update it with 'wendy --device vm:%s device update', "+
		"or use 'wendy --device vm:%s device update --binary <path-to-agent-binary>' for a development build. "+
		"The selected release or binary must include virtual robot support", e.Name, e.Info.GetVersion(), e.Runtime.AgentFeature, e.Name, e.Name)
}

// RequireCapability accepts only an agent advertising the right VM board and
// robot feature. A physical device or version number alone never qualifies.
func RequireCapability(ctx context.Context, conn *grpcclient.AgentConnection, kind string) error {
	runtime, err := RuntimeForKind(kind)
	if err != nil {
		return err
	}
	if conn == nil || conn.AgentService == nil {
		return fmt.Errorf("managed %s runtime requires a verified agent connection", runtime.Name)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return fmt.Errorf("checking virtual robot agent support: %w", err)
	}
	if IsVM(info) && slices.Contains(info.GetFeatureset(), runtime.AgentFeature) {
		return nil
	}
	return &AgentCapabilityError{Name: conn.SimulatorName, Runtime: runtime, Info: info}
}

// IsVM reports whether the agent runs on one of the WendyOS VM
// boards. Physical devices, x86 ones included, never qualify for virtual
// robots. The reported OS is the WendyOS distribution, or the kernel platform
// on older agents.
func IsVM(info *agentpb.GetAgentVersionResponse) bool {
	if info == nil || (info.GetOs() != "linux" && info.GetOs() != "wendyos") {
		return false
	}
	_, ok := vm.ArchForBoard(info.GetDeviceType())
	return ok
}

// AppVersion pins the container version to the validated source digest.
func AppVersion(p vm.RobotProfile) string {
	source := strings.TrimPrefix(p.SourceDigest, "sha256:")
	return "0.1.0-" + source[:min(12, len(source))]
}
