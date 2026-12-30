package commands

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"google.golang.org/grpc"
)

func TestLadderRaceKeepsPrimaryCertificateRejection(t *testing.T) {
	for _, backupOutcome := range []string{"completed", "canceled", "deadline", "identity refusal during cancellation"} {
		for _, entryPoint := range []string{"ladder", "connect address"} {
			t.Run(backupOutcome+"/"+entryPoint, func(t *testing.T) {
				storedCerts := []config.CertificateInfo{{OrganizationID: 7}}
				cfg := &config.Config{Auth: []config.AuthConfig{{Certificates: storedCerts}}}
				cfg.SetDevicePin("pi.local", 7, "cloud.test:443", "42", "")
				setTempConfig(t, cfg)
				setPinCache(t)
				budget := 3 * time.Second
				if backupOutcome == "deadline" {
					budget = 100 * time.Millisecond
				}
				ctx, cancel := context.WithTimeout(context.Background(), budget)
				defer cancel()
				primaryErr := errors.New("remote error: tls: bad certificate")
				stubMTLSCandidate(t, func(workerCtx context.Context, worker *agentdial.Walk, candidate string, isPrimary bool) (*grpcclient.AgentConnection, error) {
					if isPrimary {
						worker.RecordMTLSErr(candidate, primaryErr, true)
						worker.PrimaryMTLSPortCertFails = 1
						worker.PrimaryObservedOrg = 7
						worker.AnyCertRejection = true
						return nil, nil
					}
					if backupOutcome == "completed" {
						worker.RecordMTLSErr(candidate, errors.New("connection refused"), false)
						return nil, nil
					}
					if backupOutcome != "deadline" {
						cancel()
					}
					<-workerCtx.Done()
					worker.RecordMTLSErr(candidate, workerCtx.Err(), false)
					if backupOutcome == "identity refusal during cancellation" {
						return nil, agentdial.IdentityRefusal("pi.local", &certs.IdentityMismatchError{WantOrg: 7, WantAsset: "42", GotOrg: 7, GotAsset: "43"})
					}
					return nil, workerCtx.Err()
				})
				originalPlaintext := cliDial.ConnectPlaintext
				t.Cleanup(func() { cliDial.ConnectPlaintext = originalPlaintext })
				cliDial.ConnectPlaintext = func(context.Context, string) (*grpcclient.AgentConnection, error) {
					t.Error("certificate rejection or cancellation must not offer plaintext")
					return grpcclient.NewFromConn(nil), nil
				}
				target := agentdial.Target{Expected: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}, Addr: "192.0.2.1:50051", Candidates: []string{"192.0.2.1:50051", "[fd00::1]:50051"}}
				var conn *grpcclient.AgentConnection
				var mtlsErr, err error
				if entryPoint == "ladder" {
					conn, mtlsErr, err = cliDial.WithCerts(ctx, target, storedCerts)
				} else {
					conn, err = connectAgentAtAddressKeyed(ctx, target.Addr, "pi.local", func() bool { return false }, target.Candidates...)
				}
				if conn != nil {
					conn.Close()
					t.Fatal("failed candidates returned a connection")
				}
				if backupOutcome == "identity refusal during cancellation" {
					if !errors.Is(err, agentdial.ErrDeviceIdentityRefused) {
						t.Fatalf("error = %v, want identity refusal ahead of certificate rejection", err)
					}
					return
				}
				var rejected agentdial.TLSHandshakeRejectedError
				if !errors.As(err, &rejected) || !errors.Is(err, primaryErr) {
					t.Fatalf("error = %v, want primary certificate rejection with its cause", err)
				}
				if entryPoint == "ladder" && !errors.Is(mtlsErr, primaryErr) {
					t.Fatalf("mTLS error = %v, want primary certificate rejection", mtlsErr)
				}
			})
		}
	}
}

func TestDialAddrDoesNotRetryCertificatesAfterTCPFailure(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	addr := deadAgentAddr(t)
	walk := &agentdial.Walk{Target: agentdial.Target{Addr: addr, Expected: &certs.WendyIdentity{OrgID: 7, EntityType: certs.EntityAsset, EntityID: "42"}}}
	for i := 0; i < 7; i++ {
		walk.AllCerts = append(walk.AllCerts, selfSignedCLICert(t, i+1))
		walk.ProbeOrder = append(walk.ProbeOrder, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := walk.DialAddr(ctx, addr, true)
	if conn != nil {
		conn.Close()
		t.Fatal("closed ports returned a connection")
	}
	if err != nil {
		t.Fatalf("transport failure should allow other addresses: %v", err)
	}
	if len(walk.Attempts) != 2 {
		t.Fatalf("got %d attempts for seven certificates, want one per port", len(walk.Attempts))
	}
	if walk.PrimaryRejectedOurCert() || walk.AnyCertRejection {
		t.Fatal("a TCP failure was reported as a certificate rejection")
	}
	if walk.PrimaryMTLSPortNonCertFails != 1 {
		t.Fatalf("primary mTLS port failures = %d, want 1", walk.PrimaryMTLSPortNonCertFails)
	}
}

func TestDialAddrDoesNotRetryCertificatesOnPlaintextPort(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)

	addr := deadAgentAddr(t)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("cannot listen on %s: %v", addr, err)
	}
	server := grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	storedCerts := make([]config.CertificateInfo, 4)
	for i := range storedCerts {
		storedCerts[i] = selfSignedCLICert(t, i+1)
	}

	walk := &agentdial.Walk{Target: agentdial.Target{Addr: addr}}
	for i := range storedCerts {
		walk.AllCerts = append(walk.AllCerts, storedCerts[i])
		walk.ProbeOrder = append(walk.ProbeOrder, i)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, dialErr := walk.DialAddr(ctx, addr, true)
	if conn != nil {
		conn.Close()
		t.Fatal("plaintext server returned an mTLS connection")
	}
	if dialErr != nil {
		t.Fatalf("unexpected error from plaintext probe: %v", dialErr)
	}
	if len(walk.Attempts) != 2 {
		t.Fatalf("got %d attempts across 4 certificates, want 2 (1 on plaintext port + 1 on port+1)", len(walk.Attempts))
	}
	if walk.PrimaryRejectedOurCert() || walk.AnyCertRejection {
		t.Fatal("plaintext port was misclassified as certificate rejection")
	}

	// Unpinned target falls back to plaintext after the single probe per port.
	var plaintextCalls atomic.Int32
	origPlaintext := cliDial.ConnectPlaintext
	t.Cleanup(func() { cliDial.ConnectPlaintext = origPlaintext })
	cliDial.ConnectPlaintext = func(_ context.Context, gotAddr string) (*grpcclient.AgentConnection, error) {
		plaintextCalls.Add(1)
		if gotAddr != addr {
			t.Errorf("plaintext fallback addr = %q, want %q", gotAddr, addr)
		}
		return nil, errors.New("stop after verifying plaintext fallback")
	}
	_, _, ladderErr := cliDial.WithCerts(ctx, cliDial.NewTarget("", addr), storedCerts)
	if ladderErr == nil || !strings.Contains(ladderErr.Error(), "stop after verifying plaintext fallback") {
		t.Fatalf("expected unpinned target to reach plaintext fallback, got %v", ladderErr)
	}
	if plaintextCalls.Load() != 1 {
		t.Fatalf("plaintextCalls = %d, want 1", plaintextCalls.Load())
	}

	// Pinned target still preserves the answered-without-TLS diagnostic and refuses plaintext.
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		"orin": {OrgID: 1, CloudGRPC: "grpc.wendy.dev:443", AssetID: "42", Source: config.PinSourceLAN},
	}})
	_, _, pinnedErr := cliDial.WithCerts(ctx, cliDial.NewTarget("orin.local", addr), storedCerts)
	if pinnedErr == nil || !strings.Contains(pinnedErr.Error(), "answered without TLS") {
		t.Fatalf("pinned target error = %v, want answered without TLS diagnostic", pinnedErr)
	}
	if plaintextCalls.Load() != 1 {
		t.Fatalf("pinned target dialed plaintext! plaintextCalls = %d", plaintextCalls.Load())
	}
}
