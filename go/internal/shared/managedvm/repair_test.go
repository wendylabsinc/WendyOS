package managedvm

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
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

func TestRepairRejectsReusedPortBeforeUploadOrReconnect(t *testing.T) {
	var closed testCloser
	const name = "sample"
	owner := name
	dials := 0
	service, store := testService(t, "", Adapters{
		ConnectAgent: func(_ context.Context, got, addr string) (*grpcclient.AgentConnection, *agentpb.GetAgentVersionResponse, error) {
			dials++
			if got != name || addr != "127.0.0.1:53400" {
				t.Fatalf("unexpected target: %s at %s", got, addr)
			}
			conn := &grpcclient.AgentConnection{SimulatorName: got, Addr: addr}
			conn.AddCloser(&closed)
			board := "vm-arm64"
			return conn, &agentpb.GetAgentVersionResponse{Os: "wendyos", DeviceType: &board, CpuArchitecture: "arm64"}, nil
		},
		InstallAgent: func(ctx context.Context, repair AgentRepair) (*grpcclient.AgentConnection, string, error) {
			if err := repair.CheckTarget(); err != nil {
				t.Fatal(err)
			}
			owner = "new-owner"
			if err := repair.CheckTarget(); err == nil {
				t.Fatal("upload authorized after VM changed")
			}
			fresh, err := repair.Reconnect(ctx)
			return fresh, "", err
		},
	})
	service.Robots.Statuses = func() ([]vm.Status, error) {
		return []vm.Status{{Name: owner, Running: true, State: vm.State{NetMode: vm.NetUser, AgentPort: 53400}}}, nil
	}
	pin, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "old")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRobotProfile(name, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateAgent(t.Context(), name); err == nil || owner == name || dials != 1 || !closed.closed {
		t.Fatalf("reused agent port reached a second guest: dials=%d closed=%v err=%v", dials, closed.closed, err)
	}
}

func TestRuntimeUpdateRetainsPinWhenNamedAgentLostItsPort(t *testing.T) {
	service, store := testService(t, "", Adapters{})
	pin, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "old")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CreateRobotProfile("sample", pin); err != nil {
		t.Fatal(err)
	}
	service.Robots.Statuses = func() ([]vm.Status, error) { return nil, nil }
	conn := &grpcclient.AgentConnection{SimulatorName: "sample", Addr: "127.0.0.1:53400"}
	if err := service.Robots.Reconcile(t.Context(), conn, true); err == nil {
		t.Fatal("accepted expired VM forward")
	}
	got, exists, err := store.ReadRobotProfile("sample")
	if err != nil || !exists || got != pin {
		t.Fatalf("profile changed on failed target check: %+v %v", got, err)
	}
}
