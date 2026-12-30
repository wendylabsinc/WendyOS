package backend

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type deviceWiFiAgent struct {
	pb.UnimplementedWendyWiFiServiceServer
	mu           sync.Mutex
	ssid         string
	joins        []*pb.ConnectToWiFiRequest
	lostResponse bool
	reject       string
	failRead     bool
	scans        atomic.Int32
	known        atomic.Int32
	block        chan struct{}
}

func (a *deviceWiFiAgent) GetWiFiStatus(ctx context.Context, _ *pb.GetWiFiStatusRequest) (*pb.GetWiFiStatusResponse, error) {
	if a.block != nil {
		close(a.block)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failRead {
		a.failRead = false
		return nil, status.Error(codes.Unavailable, "old link ended")
	}
	return &pb.GetWiFiStatusResponse{Connected: true, Ssid: proto.String(a.ssid)}, nil
}
func (a *deviceWiFiAgent) ListWiFiNetworks(context.Context, *pb.ListWiFiNetworksRequest) (*pb.ListWiFiNetworksResponse, error) {
	a.scans.Add(1)
	return &pb.ListWiFiNetworksResponse{}, nil
}
func (a *deviceWiFiAgent) ListKnownWiFiNetworks(context.Context, *pb.ListKnownWiFiNetworksRequest) (*pb.ListKnownWiFiNetworksResponse, error) {
	a.known.Add(1)
	return &pb.ListKnownWiFiNetworksResponse{Networks: []*pb.ListKnownWiFiNetworksResponse_KnownWiFiNetwork{{Ssid: "Saved"}}}, nil
}
func (a *deviceWiFiAgent) ConnectToWiFi(_ context.Context, req *pb.ConnectToWiFiRequest) (*pb.ConnectToWiFiResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.joins = append(a.joins, proto.Clone(req).(*pb.ConnectToWiFiRequest))
	if a.reject != "" {
		return &pb.ConnectToWiFiResponse{Success: false, ErrorMessage: proto.String(a.reject)}, nil
	}
	a.ssid = req.GetSsid()
	if a.lostResponse {
		a.failRead = true
		return nil, status.Error(codes.Unavailable, "response lost after Wi-Fi changed")
	}
	return &pb.ConnectToWiFiResponse{Success: true}, nil
}

func deviceWiFiFixture(t *testing.T, a *deviceWiFiAgent, trusted bool) (*Backend, *atomic.Int32) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterWendyWiFiServiceServer(server, a)
	go server.Serve(listener)
	b := newTestBackend()
	dials := &atomic.Int32{}
	b.connectTarget = func(ctx context.Context, selector string) (*grpcclient.AgentConnection, liteConnection, error) {
		if selector != "mesh://selected-device" {
			t.Errorf("target changed: %s", selector)
		}
		dials.Add(1)
		conn, err := grpc.NewClient("passthrough:///wifi", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
		if err != nil {
			return nil, nil, err
		}
		client := grpcclient.NewFromConn(conn)
		client.IsMTLS = trusted
		client.AgentService = vpnProbeClient{call: func(context.Context) error { return nil }}
		return client, nil, nil
	}
	t.Cleanup(func() { b.deviceWiFiReset(true); server.Stop(); listener.Close() })
	return b, dials
}

func TestDeviceWiFiOwnsSessionAndReadsOnlyWiFi(t *testing.T) {
	a := &deviceWiFiAgent{ssid: "Original"}
	b, _ := deviceWiFiFixture(t, a, true)
	b.session = 42
	preview := b.PreviewCreate()
	id := b.DeviceWiFiCreate("mesh://selected-device", false)
	value, err := b.DeviceWiFiRead(id, true)
	if err != nil || value.WiFi.GetSsid() != "Original" {
		t.Fatalf("read: %v %v", value, err)
	}
	if a.scans.Load() != 1 || a.known.Load() != 1 {
		t.Fatal("missing initial Wi-Fi inventory")
	}
	if _, err = b.DeviceWiFiRead(id, false); err != nil {
		t.Fatal(err)
	}
	if a.scans.Load() != 1 || a.known.Load() != 1 {
		t.Fatal("status confirmation rescanned")
	}
	b.DeviceWiFiClose(id)
	if b.session != 42 || b.conn != nil || b.preview(preview) == nil {
		t.Fatal("settings replaced interactive state or preview")
	}
	b.PreviewClose(preview)
}

func TestDeviceWiFiLostJoinResponseNeverReplaysMutation(t *testing.T) {
	a := &deviceWiFiAgent{ssid: "Original", lostResponse: true}
	b, dials := deviceWiFiFixture(t, a, true)
	id := b.DeviceWiFiCreate("mesh://selected-device", false)
	if _, err := b.DeviceWiFiRead(id, false); err != nil {
		t.Fatal(err)
	}
	if outcome, err := b.DeviceWiFiJoin(id, "Saved", "", 4, false); err == nil || outcome != WiFiJoinUnconfirmed {
		t.Fatalf("expected lost response: %v %v", outcome, err)
	}
	value, err := b.DeviceWiFiRead(id, false)
	if err != nil || value.WiFi.GetSsid() != "Saved" {
		t.Fatalf("reconcile: %v %v", value, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.joins) != 1 || dials.Load() != 2 {
		t.Fatalf("joins=%d dials=%d", len(a.joins), dials.Load())
	}
	if a.joins[0].Security != nil || a.joins[0].Hidden != nil {
		t.Fatal("did not preserve saved credentials")
	}
}

func TestDeviceWiFiJoinReportsHowFarItGot(t *testing.T) {
	a := &deviceWiFiAgent{ssid: "Original"}
	b, _ := deviceWiFiFixture(t, a, true)
	id := b.DeviceWiFiCreate("mesh://selected-device", false)
	if _, err := b.DeviceWiFiRead(id, false); err != nil {
		t.Fatal(err)
	}
	join := func(password string) (WiFiJoinOutcome, error) {
		return b.DeviceWiFiJoin(id, "Other", password, 4, false)
	}
	if outcome, err := join("short"); err == nil || outcome != WiFiJoinNotSent {
		t.Fatalf("invalid password: %v %v", outcome, err)
	}
	if outcome, err := join(""); err == nil || outcome != WiFiJoinNotSent {
		t.Fatalf("no saved password: %v %v", outcome, err)
	}
	a.mu.Lock()
	sent := len(a.joins)
	a.reject = "the network did not accept the password"
	a.mu.Unlock()
	if sent != 0 {
		t.Fatalf("requests that were not sent reached the device: %d", sent)
	}
	if outcome, err := join("password"); err == nil || outcome != WiFiJoinRejected || err.Error() != "the network did not accept the password" {
		t.Fatalf("rejected join: %v %v", outcome, err)
	}
	a.mu.Lock()
	a.reject = ""
	a.mu.Unlock()
	if outcome, err := join("password"); err != nil || outcome != WiFiJoinAccepted {
		t.Fatalf("accepted join: %v %v", outcome, err)
	}
}

func TestDeviceWiFiRejectsUnverifiedAndRetiresBeforeAccountChange(t *testing.T) {
	b, _ := deviceWiFiFixture(t, &deviceWiFiAgent{}, false)
	id := b.DeviceWiFiCreate("mesh://selected-device", false)
	if _, err := b.DeviceWiFiRead(id, false); err == nil {
		t.Fatal("accepted plaintext device")
	}
	if outcome, err := b.DeviceWiFiJoin(id, "Saved", "", 4, false); err == nil || outcome != WiFiJoinNotSent {
		t.Fatalf("write on unauthenticated device: %v %v", outcome, err)
	}
	if err := b.RetirePreviews(func() error {
		if b.DeviceWiFiCreate("mesh://selected-device", false) != 0 {
			t.Fatal("new session during account switch")
		}
		if _, err := b.DeviceWiFiRead(id, false); err == nil {
			t.Fatal("old session survived account switch")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if b.DeviceWiFiCreate("mesh://selected-device", false) == 0 {
		t.Fatal("new account remains blocked")
	}
}

func TestDeviceWiFiCancelInterruptsRead(t *testing.T) {
	a := &deviceWiFiAgent{block: make(chan struct{})}
	b, _ := deviceWiFiFixture(t, a, true)
	id := b.DeviceWiFiCreate("mesh://selected-device", false)
	done := make(chan error, 1)
	go func() { _, err := b.DeviceWiFiRead(id, false); done <- err }()
	select {
	case <-a.block:
	case <-time.After(time.Second):
		t.Fatal("read did not start")
	}
	b.DeviceWiFiCancel(id)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not cancel")
	}
	b.DeviceWiFiClose(id)
}
