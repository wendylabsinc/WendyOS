package managedvm

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"testing"
)

func TestVerifySimulatorUpdateTargetMatchesTheRecordedArchitecture(t *testing.T) {
	conn := &grpcclient.AgentConnection{SimulatorName: "sim"}
	info := func(deviceType, cpu string) *agentpb.GetAgentVersionResponse {
		return &agentpb.GetAgentVersionResponse{Os: "wendyos", DeviceType: &deviceType, CpuArchitecture: cpu}
	}
	for _, tc := range []struct {
		arch      vm.Arch
		board     string
		cpu       string
		wantMatch bool
	}{
		{vm.ArchAMD64, "vm-x86-64", "amd64", true},
		{vm.ArchARM64, "vm-arm64", "arm64", true},
		{vm.ArchARM64, "vm-x86-64", "amd64", false},
		{vm.ArchAMD64, "vm-x86-64", "arm64", false},
		{vm.ArchAMD64, "generic-x86-64", "amd64", false},
	} {
		err := verifySimulatorUpdateTarget(conn, info(tc.board, tc.cpu), "sim", tc.arch)
		if (err == nil) != tc.wantMatch {
			t.Errorf("recorded %s, agent %s/%s: %v", tc.arch, tc.board, tc.cpu, err)
		}
		if err != nil && err.Error() != `agent update requires the verified WendyOS VM "sim"` {
			t.Errorf("error text = %q", err)
		}
	}
}
