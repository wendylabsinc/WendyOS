package cloudrelay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// hardwareRelay records the hardware report of each presence lease request.
type hardwareRelay struct {
	*testRelay
	reports chan *pb.DeviceHardware
}

func (r *hardwareRelay) IssuePresenceLease(ctx context.Context, req *pb.IssuePresenceLeaseRequest) (*pb.IssuePresenceLeaseResponse, error) {
	r.reports <- req.GetHardware()
	return r.testRelay.IssuePresenceLease(ctx, req)
}

func startHardwareRelay(t *testing.T) (*hardwareRelay, *Agent) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	verifier := &Verifier{Issuer: "https://cloud.test", fetched: time.Now(), keys: map[string]jwk{"test": {Kid: "test", Kty: "EC", Alg: "ES256", Crv: "P-256", X: b64.EncodeToString(key.X.FillBytes(make([]byte, 32))), Y: b64.EncodeToString(key.Y.FillBytes(make([]byte, 32)))}}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &hardwareRelay{testRelay: &testRelay{t: t, endpoint: listener.Addr().String(), cloudKey: key, verifier: verifier}, reports: make(chan *pb.DeviceHardware, 4)}
	srv := grpc.NewServer()
	pb.RegisterTunnelAuthorizationServiceServer(srv, r)
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)
	a := &Agent{Endpoint: r.endpoint, Verifier: verifier, StateDir: t.TempDir(), Credentials: func() (string, string, []byte) { return "", "", nil }, Logger: zap.NewNop(), dialCloud: func(endpoint, _, _ string, _ []byte) (*grpc.ClientConn, error) {
		return grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}}
	if err := a.keys(); err != nil {
		t.Fatal(err)
	}
	return r, a
}

// Cloud refreshes its inventory from what each lease request reports, so the
// report has to be read again for every request, not kept from the first one.
func TestEachPresenceLeaseRequestReportsCurrentHardware(t *testing.T) {
	r, a := startHardwareRelay(t)
	osVersion := "WendyOS-0.19.5"
	a.Hardware = func() *pb.DeviceHardware { return &pb.DeviceHardware{OsVersion: proto.String(osVersion)} }
	for _, want := range []string{"WendyOS-0.19.5", "WendyOS-0.22.0"} {
		osVersion = want
		if _, _, err := a.requestLease(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := <-r.reports; got.GetOsVersion() != want {
			t.Fatalf("reported OS version %q, want %q", got.GetOsVersion(), want)
		}
	}
}

// The report is only for display. A device must stay reachable through Cloud
// when it has none, or one that cannot be encoded.
func TestPresenceLeaseSurvivesAMissingOrUnencodableHardwareReport(t *testing.T) {
	for name, hardware := range map[string]func() *pb.DeviceHardware{
		"no source":     nil,
		"empty report":  func() *pb.DeviceHardware { return nil },
		"invalid UTF-8": func() *pb.DeviceHardware { return &pb.DeviceHardware{OsVersion: proto.String("0.22\xff")} },
	} {
		t.Run(name, func(t *testing.T) {
			r, a := startHardwareRelay(t)
			a.Hardware = hardware
			if _, _, err := a.requestLease(t.Context()); err != nil {
				t.Fatalf("lease refused over the hardware report: %v", err)
			}
			if got := <-r.reports; got != nil {
				t.Fatalf("reported %v, want no report", got)
			}
		})
	}
}
