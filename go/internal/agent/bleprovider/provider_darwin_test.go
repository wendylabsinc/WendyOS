//go:build darwin

package bleprovider

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func TestDarwinOutboundTLSAuthenticatesPeer(t *testing.T) {
	issue, credentials, _ := resumptionCredentialsWithIssuer(t, lowFixture, "peer device issuer")
	peer := issue(peerFixture)
	alternate := issue(lowFixture)
	foreignIssue, _, _ := resumptionCredentials(t)
	untrusted := foreignIssue(peer.Device)

	if _, err := credentials.Verify(alternate.Certificate.Certificate, time.Now()); err != nil {
		t.Fatalf("learning the peer's issuer: %v", err)
	}
	// Use a new leaf so caching the warm-up leaf's verified path cannot
	// stand in for rebuilding the TLS chain with the remembered issuer.
	leafOnly := issue(alternate.Device).Certificate
	leafOnly.Certificate = leafOnly.Certificate[:1]
	if _, err := credentials.Verify(leafOnly.Certificate, time.Now()); err == nil {
		t.Fatal("fixture leaf was accepted without completing its TLS issuer chain")
	}

	for _, tc := range []struct {
		name        string
		certificate tls.Certificate
		advertised  meshid.Device
		server      []tls.CurveID
		negotiate   bool
		wantGroup   tls.CurveID
		wantError   string
	}{
		{name: "negotiated cached issuer", certificate: alternate.Certificate, advertised: alternate.Device, server: localmesh.BLEKeyExchangeGroups(), negotiate: true, wantGroup: tls.X25519MLKEM768},
		{name: "hybrid", certificate: peer.Certificate, advertised: peer.Device, server: localmesh.BLEKeyExchangeGroups(), wantGroup: tls.X25519MLKEM768},
		{name: "legacy X25519", certificate: peer.Certificate, advertised: peer.Device, server: []tls.CurveID{tls.X25519}, wantGroup: tls.X25519},
		{name: "cached issuer", certificate: leafOnly, advertised: alternate.Device, server: []tls.CurveID{tls.X25519}, wantGroup: tls.X25519},
		{name: "untrusted X25519 peer", certificate: untrusted.Certificate, advertised: peer.Device, server: []tls.CurveID{tls.X25519}, wantError: "unknown authority"},
		{name: "wrong advertised hint", certificate: peer.Certificate, advertised: alternate.Device, server: localmesh.BLEKeyExchangeGroups(), wantError: "BLE mesh peer mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			advertisement, err := NewAdvertisement(tc.advertised.UUID(), "test", DefaultPSM)
			if err != nil {
				t.Fatal(err)
			}
			clientConfig, authenticated := darwinClientTLS(credentials, advertisement)
			serverConfig := &tls.Config{
				MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
				NextProtos: []string{ALPN}, Certificates: []tls.Certificate{tc.certificate},
				CurvePreferences: tc.server, SessionTicketsDisabled: true,
			}
			serverConfig.ClientAuth = tls.RequireAnyClientCert
			if tc.negotiate {
				if len(alternate.Certificate.Certificate) < 2 {
					t.Fatal("fixture must have an intermediate to omit")
				}
				serverConfig.VerifyConnection = func(state tls.ConnectionState) error {
					chain := make([][]byte, len(state.PeerCertificates))
					for i, cert := range state.PeerCertificates {
						chain[i] = cert.Raw
					}
					identity, err := alternate.VerifyTLS(chain, time.Now())
					if err == nil && identity.Device != credentials.Device {
						t.Errorf("unexpected client identity %v", identity.Device)
					}
					return err
				}
				alternate.ConfigureTLSServer(serverConfig)
			}
			listener, err := tls.Listen("tcp4", "127.0.0.1:0", serverConfig)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp4", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			server, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.(*tls.Conn).HandshakeContext(ctx) }()
			client := tls.Client(raw, clientConfig)
			_, err = handshakeMeshOutbound(ctx, client)
			serverErr := <-serverDone
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || authenticated.IsValid() {
					t.Fatalf("handshake error = %v, authenticated peer = %v, want %q rejection", err, *authenticated, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("client handshake: %v", err)
			}
			if serverErr != nil {
				t.Fatalf("server handshake: %v", serverErr)
			}
			state := client.ConnectionState()
			if tc.negotiate {
				if state.NegotiatedProtocol == ALPN || localmesh.ApplicationProtocol(state.NegotiatedProtocol) != ALPN {
					t.Fatalf("expected negotiated issuer hints, got %q", state.NegotiatedProtocol)
				}
				if n := len(state.PeerCertificates); n != 1 {
					t.Fatalf("server presented %d certificates, expected only the leaf", n)
				}
			} else if state.NegotiatedProtocol != ALPN {
				t.Fatalf("legacy server negotiated %q", state.NegotiatedProtocol)
			}
			if got := state.CurveID; got != tc.wantGroup || *authenticated != tc.advertised {
				t.Fatalf("key exchange = %v, peer = %v, want %v / %v", got, *authenticated, tc.wantGroup, tc.advertised)
			}
		})
	}
}
