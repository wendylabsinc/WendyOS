package backend

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestUnitreePairingRejectsStaleAgentSession(t *testing.T) {
	b := newTestBackend()
	if _, err := b.UnitreePairings(99); err == nil {
		t.Fatal("stale list accepted")
	}
	if err := b.PairUnitree(99, "GO2-123", "Go2", "192.168.1.20", "global", "", ""); err == nil {
		t.Fatal("stale pair accepted")
	}
	if err := b.ForgetUnitree(99, "GO2-123"); err == nil {
		t.Fatal("stale forget accepted")
	}
}

type desktopUnitreeService struct {
	pb.WendyUnitreeServiceClient
	listed, found             []*pb.UnitreeRobot
	listErr, scanErr, pairErr error
	request                   *pb.PairUnitreeRequest
	known                     []string
}

func (f *desktopUnitreeService) ListUnitreePairings(context.Context, *pb.ListUnitreePairingsRequest, ...grpc.CallOption) (*pb.ListUnitreePairingsResponse, error) {
	return &pb.ListUnitreePairingsResponse{Robots: f.listed}, f.listErr
}
func (f *desktopUnitreeService) DiscoverUnitreeRobots(_ context.Context, r *pb.DiscoverUnitreeRobotsRequest, _ ...grpc.CallOption) (*pb.DiscoverUnitreeRobotsResponse, error) {
	f.known = r.KnownSerials
	return &pb.DiscoverUnitreeRobotsResponse{Robots: f.found}, f.scanErr
}
func (f *desktopUnitreeService) PairUnitree(_ context.Context, r *pb.PairUnitreeRequest, _ ...grpc.CallOption) (*pb.PairUnitreeResponse, error) {
	f.request = r
	return &pb.PairUnitreeResponse{Robot: &pb.UnitreeRobot{Serial: r.Serial, Paired: true}}, f.pairErr
}
func unitreePairingBackend(f *desktopUnitreeService) *Backend {
	b := newTestBackend()
	b.session = 1
	b.conn = &grpcclient.AgentConnection{UnitreeService: f, IsMTLS: true}
	return b
}
func TestUnitreePairingsMergeUsesSavedConnectionStatus(t *testing.T) {
	f := &desktopUnitreeService{
		listed: []*pb.UnitreeRobot{{Serial: "saved", Name: "My Go2", Address: "192.168.1.2", Paired: true, Connected: false}},
		found:  []*pb.UnitreeRobot{{Serial: "saved", Name: "Unitree Go2", Address: "192.168.1.3", Connected: true}, {Serial: "new", Name: "Unitree Go2", Address: "192.168.1.4"}},
	}
	result, err := unitreePairingBackend(f).UnitreePairings(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Robots) != 2 {
		t.Fatalf("robots: %+v", result.Robots)
	}
	saved := result.Robots[1]
	if saved.Name != "My Go2" || saved.Address != "192.168.1.3" || !saved.Paired || saved.Connected {
		t.Fatalf("saved: %+v", saved)
	}
	if len(f.known) != 1 || f.known[0] != "saved" {
		t.Fatalf("known: %v", f.known)
	}
}
func TestUnitreePairingsRetainSavedRobotsOnScanFailure(t *testing.T) {
	f := &desktopUnitreeService{listed: []*pb.UnitreeRobot{{Serial: "saved", Paired: true}}, scanErr: errors.New("unavailable")}
	result, err := unitreePairingBackend(f).UnitreePairings(1)
	if err != nil || len(result.Robots) != 1 || result.Warning == "" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	f.listErr = errors.New("unauthenticated")
	if _, err := unitreePairingBackend(f).UnitreePairings(1); err == nil {
		t.Fatal("pairing state failure hidden")
	}
}
func TestUnitreePairRequiresAuthenticatedAgentAndRedactsFailures(t *testing.T) {
	f := &desktopUnitreeService{pairErr: errors.New("secret from server")}
	b := unitreePairingBackend(f)
	b.conn.IsMTLS = false
	if b.PairUnitree(1, "GO2-123", "Go2", "192.168.1.2", "global", "", "") == nil {
		t.Fatal("insecure transport accepted")
	}
	if f.request != nil {
		t.Fatal("sent pairing over insecure transport")
	}
	b.conn.IsMTLS = true
	err := b.PairUnitree(1, "GO2-123", "Go2", "192.168.1.2", "global", "", "")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unsafe error: %v", err)
	}
	if f.request == nil || f.request.Token != "" || f.request.EncryptionKey != "" {
		t.Fatal("unexpected credential in reconnect request")
	}
}

func TestUnitreePairPreservesSafeAgentDiagnostic(t *testing.T) {
	const busy = "Go2 is already connected to another controller. Disconnect the Unitree Go app or ask the other operator to disconnect, then retry."
	for _, tc := range []struct {
		name, message, want string
	}{
		{"busy", busy, busy},
		{"older agent busy", "Go2 is already connected to another controller. Arrange a handoff with its operator before retrying.", busy},
		{"unanswered", "The robot did not answer the connection request. Check its IP address and network.", "did not answer"},
		{"unknown", "remote-secret", "connection setup failed"},
		{"appended secret", busy + " remote-secret", "connection setup failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &desktopUnitreeService{pairErr: status.Error(codes.Unavailable, tc.message)}
			err := unitreePairingBackend(f).PairUnitree(1, "GO2-123", "Go2", "192.168.1.2", "global", "", "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "remote-secret") {
				t.Fatalf("unsafe or missing agent diagnostic: %v", err)
			}
		})
	}
}
