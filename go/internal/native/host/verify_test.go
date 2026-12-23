package host

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/onboarding"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

func TestFirstBootRejectsImplicitTargets(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	if err := VerifyFirstBoot(t.Context(), onboarding.VerifyOptions{}); err == nil || !strings.Contains(err.Error(), "explicit device address") {
		t.Fatalf("missing address: %v", err)
	}
	t.Setenv("WENDY_AGENT_SOCKET", "override")
	if err := VerifyFirstBoot(t.Context(), onboarding.VerifyOptions{Address: "test.invalid"}); err == nil || !strings.Contains(err.Error(), "WENDY_AGENT_SOCKET") {
		t.Fatalf("socket override: %v", err)
	}
}

type firstBootAgent struct {
	pb.UnimplementedWendyAgentServiceServer
	pb.UnimplementedWendyProvisioningServiceServer
}

func (*firstBootAgent) GetAgentVersion(context.Context, *pb.GetAgentVersionRequest) (*pb.GetAgentVersionResponse, error) {
	return &pb.GetAgentVersionResponse{Version: "fixture", DeviceType: proto.String("test-board"), OsVersion: proto.String("WendyOS-1.0")}, nil
}
func (*firstBootAgent) IsProvisioned(context.Context, *pb.IsProvisionedRequest) (*pb.IsProvisionedResponse, error) {
	return &pb.IsProvisionedResponse{Response: &pb.IsProvisionedResponse_NotProvisioned{NotProvisioned: &pb.NotProvisionedResponse{}}}, nil
}

func TestFirstBootChecksSelectedAgent(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	agent := &firstBootAgent{}
	pb.RegisterWendyAgentServiceServer(server, agent)
	pb.RegisterWendyProvisioningServiceServer(server, agent)
	go server.Serve(l)
	t.Cleanup(server.Stop)
	opts := onboarding.VerifyOptions{Address: l.Addr().String(), DeviceType: "test-board", OSVersion: "1.0"}
	if err := VerifyFirstBoot(t.Context(), opts); err != nil {
		t.Fatal(err)
	}
	opts.RequireEnrollment = true
	if err := VerifyFirstBoot(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "enrollment") {
		t.Fatalf("unchecked enrollment: %v", err)
	}
	opts.OSVersion = "2.0"
	if err := VerifyFirstBoot(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "OS version") {
		t.Fatalf("wrong release: %v", err)
	}
}
