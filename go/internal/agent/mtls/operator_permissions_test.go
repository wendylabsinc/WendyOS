package mtls

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/rpcauth"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The operator server (LAN listener, cloud relay and, through the same
// constructor, mesh-native ingress) refuses an enforced call before dispatch
// and lets a sign-in certificate reach the discovery set.
func TestServerEnforcesOperatorPermissions(t *testing.T) {
	t.Setenv("WENDY_OPERATOR_PERMISSIONS", "enforce")
	const tenant = "11111111-1111-4111-8111-111111111111"
	now := time.Now()
	root, rootKey := expiryTestCertificate(t, "root", now, now.Add(time.Hour), nil, nil, true)
	leaf := func(principal string) (*x509.Certificate, *ecdsa.PrivateKey) {
		cert, key := expiryTestCertificate(t, principal, now, now.Add(time.Hour), root, rootKey, false)
		cert.URIs = []*url.URL{{Scheme: "spiffe", Host: "wendy.sh", Path: "/tenant/" + tenant + "/" + principal}}
		der, err := x509.CreateCertificate(rand.Reader, cert, root, key.Public(), rootKey)
		if err != nil {
			t.Fatal(err)
		}
		if cert, err = x509.ParseCertificate(der); err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
	serverCert, serverKey := leaf("device/22222222-2222-4222-8222-222222222222")
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverCert.Raw}))
	chainPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER}))
	scope := certs.Scope{TenantUUID: tenant}
	// An unknown mode keeps the listener down rather than guessing.
	t.Setenv("WENDY_OPERATOR_PERMISSIONS", "enforced")
	if _, err := NewServer(certPEM, chainPEM, keyPEM, zap.NewNop(), time.Time{}, scope, interceptor.OrgModeStrict); err == nil {
		t.Fatal("server started with an unknown operator permission mode")
	}
	t.Setenv("WENDY_OPERATOR_PERMISSIONS", "enforce")
	dispatched := 0
	server, err := NewServer(certPEM, chainPEM, keyPEM, zap.NewNop(), time.Time{}, scope, interceptor.OrgModeStrict,
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			dispatched++
			if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
				return err
			}
			return stream.SendMsg(&emptypb.Empty{})
		}))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	clientCert, clientKey := leaf("operator/alice")
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		Certificates:       []tls.Certificate{{Certificate: [][]byte{clientCert.Raw}, PrivateKey: clientKey}},
		InsecureSkipVerify: true, // the server's checks are under test
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := conn.Invoke(ctx, "/wendy.agent.services.v1.WendyAgentService/GetAgentVersion", &emptypb.Empty{}, &emptypb.Empty{}); err != nil {
		t.Fatalf("discovery call refused: %v", err)
	}
	err = conn.Invoke(ctx, "/wendy.agent.services.v1.WendyShellService/HostShell", &emptypb.Empty{}, &emptypb.Empty{})
	if !rpcauth.Is(err, rpcauth.EntitlementRequired) {
		t.Fatalf("HostShell with a sign-in certificate: %v, want %s", err, rpcauth.EntitlementRequired)
	}
	if dispatched != 1 {
		t.Fatalf("dispatched %d calls, want only the discovery call", dispatched)
	}
}
