package mtls

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/shared/ble/management"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshalpn"
)

func TestBLEManagementIssuers(t *testing.T) {
	root := testCA(t, "root", nil, true)
	issuer := testCA(t, "shared intermediate", root, true)
	chain := testChainPEM(issuer, root)
	mint := func(principal string) (string, string) {
		t.Helper()
		key, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(principal)
		if err != nil {
			t.Fatal(err)
		}
		leaf := issueTestCert(t, &x509.Certificate{
			KeyUsage:    x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
			URIs:        []*url.URL{u},
		}, issuer, key.PublicKey(), key)
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return testChainPEM(leaf), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	const device = testTenant + "device/33333333-3333-4333-8333-333333333333"
	want, err := certs.ParseDevicePrincipal(device)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, serverKey := mint(device)
	operatorCert, operatorKey := mint(testTenant + "operator/alice")
	server, err := NewBLEManagementTLSConfig(serverCert, chain, serverKey, nil, time.Time{}, interceptor.OrgModeStrict)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// Reuse one listener across negotiated and ordinary handshakes. Inspect
	// actual TLS state, before the verifier fills in locally known issuers.
	for _, tc := range []struct {
		name  string
		offer []string
		count int
		deny  bool
	}{
		{"shared issuer", nil, 1, false},
		{"legacy without ALPN", []string{}, 2, false},
		{"ordinary ALPN", []string{"h2"}, 2, false},
		{"device cannot act as operator", nil, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cert, key := operatorCert, operatorKey
			if tc.deny {
				cert, key = serverCert, serverKey
			}
			client, err := ble.NewClientTLSConfig(cert, key, certs.ServerVerifyOpts{ChainPEM: chain, ExpectedIdentity: &want})
			if err != nil {
				t.Fatal(err)
			}
			if tc.offer != nil {
				client.NextProtos = tc.offer
			}
			left, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer left.Close()
			right, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer right.Close()
			deadline := time.Now().Add(5 * time.Second)
			_ = left.SetDeadline(deadline)
			_ = right.SetDeadline(deadline)
			c, s := tls.Client(left, client), tls.Server(right, server)
			done := make(chan error, 1)
			go func() { done <- c.Handshake() }()
			serverErr := s.Handshake()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if tc.deny {
				if serverErr == nil || !strings.Contains(serverErr.Error(), "management requires operator credentials") {
					t.Fatalf("expected operator rejection, got %v", serverErr)
				}
			} else if serverErr != nil {
				t.Fatalf("server handshake: %v", serverErr)
			}
			state := c.ConnectionState()
			if tc.offer == nil {
				base, hashes := meshalpn.Decode(state.NegotiatedProtocol)
				if base != "h2" || len(hashes) == 0 {
					t.Fatalf("issuer offer not selected: %q", state.NegotiatedProtocol)
				}
			}
			if got := len(state.PeerCertificates); got != tc.count {
				t.Fatalf("server sent %d certificates, want %d", got, tc.count)
			}
			if got := len(s.ConnectionState().PeerCertificates); got != tc.count {
				t.Fatalf("client sent %d certificates, want %d", got, tc.count)
			}
		})
	}
}
