package localmesh

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperator"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/revocation"
	"github.com/wendylabsinc/wendy/go/internal/testutil/crltest"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// With a grace set and the device's CRL stale beyond it, an operator revoked
// after the device's last fetch is refused over wendy net exactly as on direct
// mTLS. A device certificate, and an operator stapling current evidence, are not.
func TestWendyNetOperatorAdmissionMatchesDirectMTLS(t *testing.T) {
	p := crltest.New(t, true)
	previous := revocation.Default
	revocation.Default = revocation.New(p.Client)
	defer func() { revocation.Default = previous }()
	if err := revocation.Default.Configure(revocation.Config{Grace: 30 * time.Second}); err != nil {
		t.Fatal(err)
	}
	var floor atomic.Int64
	policy := certs.CertificateTimePolicy{Floor: func() time.Time { return time.Unix(0, floor.Load()) }}
	own := p.Issue(t, 10, testPrincipal(testTenantUUID, testDeviceAID))
	device, err := NewCredentialsWithTimePolicy(own.PEM, p.PEM, own.KeyPEM, policy)
	if err != nil {
		t.Fatal(err)
	}
	revoked := p.Issue(t, 42, "spiffe://wendy.sh/tenant/"+testTenantUUID+"/operator/mallory")
	current := p.Issue(t, 44, "spiffe://wendy.sh/tenant/"+testTenantUUID+"/operator/alice")
	peer := p.Issue(t, 43, testPrincipal(testTenantUUID, testDeviceBID))

	// The device's last fetch: a CRL ending in two minutes. Then the operator
	// is revoked, the source becomes unreachable and the device's trusted
	// clock passes NextUpdate by far more than the grace.
	now := time.Now()
	p.Respond(p.Sign(t, &x509.RevocationList{Number: big.NewInt(2), ThisUpdate: now, NextUpdate: now.Add(2 * time.Minute)}), 200)
	revocation.Default.Refresh(context.Background())
	revokedList := p.Sign(t, &x509.RevocationList{Number: big.NewInt(3), ThisUpdate: now.Add(time.Second), NextUpdate: now.Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: big.NewInt(42), RevocationTime: now}}})
	p.Respond(nil, 503)
	floor.Store(now.Add(10 * time.Minute).UnixNano())

	direct := startOperatorIngress(t, p, own, policy)
	operator := func(leaf crltest.Leaf, staple []byte) *Credentials {
		t.Helper()
		credentials, err := NewOperatorCredentials(leaf.PEM, p.PEM, leaf.KeyPEM, uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		credentials.Certificate.OCSPStaple = staple
		return credentials
	}

	// Revoked after the last fetch, no current evidence: refused on both.
	mallory := operator(revoked, nil)
	if err := attachOverWendyNet(t, device, mallory, nil, nil); !errors.Is(err, revocation.ErrUnavailable) {
		t.Fatalf("wendy net admitted an operator without evidence beyond grace: %v", err)
	}
	if err := direct(mallory.Certificate); status.Code(err) != codes.Unavailable {
		t.Fatalf("direct mTLS admitted an operator without evidence beyond grace: %v", err)
	}

	// A device certificate never fails for missing evidence, on either path.
	peerCreds, err := NewCredentials(peer.PEM, p.PEM, peer.KeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.VerifyTLS(peerCreds.Certificate.Certificate, time.Now()); err != nil {
		t.Fatalf("wendy net carrier refused a device certificate: %v", err)
	}
	if err := direct(peerCreds.Certificate); status.Code(err) == codes.Unavailable || status.Code(err) == codes.Unauthenticated {
		t.Fatalf("direct mTLS refused a device certificate: %v", err)
	}

	// An operator stapling current evidence is admitted. Wendy net goes first,
	// so its admission can only come from reading this staple.
	alice := operator(current, revokedList)
	if err := attachOverWendyNet(t, device, alice, nil, nil); err != nil {
		t.Fatalf("wendy net refused an operator stapling current evidence: %v", err)
	}
	if err := direct(alice.Certificate); err != nil {
		t.Fatalf("direct mTLS refused an operator stapling current evidence: %v", err)
	}
}

// attachOverWendyNet runs the device side of an operator router attachment as
// AcceptOperatorRouterStream does, and returns the device's admission error.
func attachOverWendyNet(t *testing.T, device, operator *Credentials, agent func(context.Context, net.Conn) error, use func(*meshoperatorlink.RouterLink)) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverConfig, err := nativeServerTLS(device)
	if err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	accepted := make(chan error, 1)
	go func() {
		secure := tls.Server(a, serverConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			accepted <- err
			return
		}
		link, err := meshoperatorlink.AcceptRouterWithTimePolicyAndOwn(ctx, secure, device.Device.Tenant(), device.primaryRoots, device.CertificateTimePolicy(), operatorOwnCredentialExpiry(device), agent, device.TLSIssuerCandidates)
		if err == nil {
			<-link.Done()
			link.Wait()
		}
		accepted <- err
	}()
	identity, err := meshoperator.VerifyPrimary(operator.Certificate.Certificate, device.primaryRoots, device.Device.Tenant(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	config := meshoperatorlink.ClientConfig{Identity: identity, Signer: operator.Signer, Instance: meshoperator.InstanceID(operator.Device.UUID()), Router: device.Device, Roots: device.primaryRoots}
	clientConfig, err := meshoperatorlink.ClientTLSConfig(config, operator.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	// The device writes its readiness only after admission, so a client that
	// completes the attachment proves the device admitted the operator.
	client := tls.Client(b, clientConfig)
	err = client.HandshakeContext(ctx)
	if err == nil {
		var link *meshoperatorlink.RouterLink
		if link, err = meshoperatorlink.RouterClient(ctx, client, config); err == nil {
			if use != nil {
				use(link)
			}
			_ = link.Close()
			link.Wait()
		}
	}
	_ = b.Close()
	refused := <-accepted
	if err == nil {
		return nil
	}
	return refused
}

// startOperatorIngress serves the agent's direct operator listener and returns
// a function making one RPC on a new connection.
func startOperatorIngress(t *testing.T, p *crltest.PKI, own crltest.Leaf, policy certs.CertificateTimePolicy) func(tls.Certificate) error {
	t.Helper()
	direct, _ := startOperatorServer(t, p, own, policy)
	return direct
}

// startOperatorServer serves one operator gRPC server on a TCP listener and,
// as the agent does, on the wendy net agent listener. It returns the direct
// RPC function and the wendy net delivery handler.
func startOperatorServer(t *testing.T, p *crltest.PKI, own crltest.Leaf, policy certs.CertificateTimePolicy) (func(tls.Certificate) error, func(context.Context, net.Conn) error) {
	t.Helper()
	server, err := mtls.NewOperatorServer(own.PEM, p.PEM, own.KeyPEM, zap.NewNop(), policy, certs.Scope{TenantUUID: testTenantUUID}, interceptor.OrgModeStrict)
	if err != nil {
		t.Fatal(err)
	}
	healthpb.RegisterHealthServer(server, health.NewServer())
	ingress := meshoperatorlink.NewAgentListener()
	go server.Serve(ingress)
	t.Cleanup(func() { _ = ingress.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	roots := x509.NewCertPool()
	roots.AddCert(p.CA)
	return func(certificate tls.Certificate) error {
		conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(grpccreds.NewTLS(&tls.Config{Certificates: []tls.Certificate{certificate}, RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS13})))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err = healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
		return err
	}, ingress.Deliver
}

// RPCs on an admitted wendy net link pass the same per-RPC revocation check as
// direct mTLS, on the router link's presentation: they work with and without a
// grace, keep working when evidence ages after admission, and stop once a
// verified CRL lists the operator.
func TestWendyNetRPCLiveRevocationCheck(t *testing.T) {
	for _, grace := range []time.Duration{-1, 30 * time.Second} {
		t.Run(grace.String(), func(t *testing.T) {
			p := crltest.New(t, true)
			previous := revocation.Default
			revocation.Default = revocation.New(p.Client)
			defer func() { revocation.Default = previous }()
			if err := revocation.Default.Configure(revocation.Config{Grace: grace}); err != nil {
				t.Fatal(err)
			}
			var floor atomic.Int64
			policy := certs.CertificateTimePolicy{Floor: func() time.Time { return time.Unix(0, floor.Load()) }}
			own := p.Issue(t, 10, testPrincipal(testTenantUUID, testDeviceAID))
			device, err := NewCredentialsWithTimePolicy(own.PEM, p.PEM, own.KeyPEM, policy)
			if err != nil {
				t.Fatal(err)
			}
			leaf := p.Issue(t, 44, "spiffe://wendy.sh/tenant/"+testTenantUUID+"/operator/alice")
			alice, err := NewOperatorCredentials(leaf.PEM, p.PEM, leaf.KeyPEM, uuid.New())
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			p.Respond(p.Sign(t, &x509.RevocationList{Number: big.NewInt(2), ThisUpdate: now, NextUpdate: now.Add(2 * time.Minute)}), 200)
			revocation.Default.Refresh(context.Background())
			_, deliver := startOperatorServer(t, p, own, policy)
			var used bool
			err = attachOverWendyNet(t, device, alice, deliver, func(link *meshoperatorlink.RouterLink) {
				used = true
				conn, err := grpc.NewClient("passthrough:///operator-agent", grpc.WithTransportCredentials(meshoperatorlink.AgentTransportCredentials(nil)),
					grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return link.OpenAgent(ctx) }))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				rpc := func() error {
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					_, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
					return err
				}
				if err := rpc(); err != nil {
					t.Fatalf("RPC over wendy net: %v", err)
				}
				// Evidence ages far beyond any grace; the source is down.
				p.Respond(nil, 503)
				floor.Store(now.Add(10 * time.Minute).UnixNano())
				if err := rpc(); err != nil {
					t.Fatalf("established wendy net link refused on aged evidence: %v", err)
				}
				revocation.Default.Offer(p.Sign(t, &x509.RevocationList{Number: big.NewInt(3), ThisUpdate: now.Add(9 * time.Minute), NextUpdate: now.Add(time.Hour),
					RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: big.NewInt(44), RevocationTime: now}}}))
				// The per-RPC check refuses it, or the link's own revocation
				// recheck has already closed the carrier.
				if err := rpc(); status.Code(err) != codes.Unauthenticated && status.Code(err) != codes.Unavailable {
					t.Fatalf("revoked operator kept RPC access over wendy net: %v", err)
				}
			})
			if err != nil || !used {
				t.Fatalf("attachment: %v", err)
			}
		})
	}
}
