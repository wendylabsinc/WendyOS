package commands

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteconnect"
	"github.com/wendylabsinc/wendy/go/internal/shared/literelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	wendypb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

// Exercise the production resolver hooks through a LAN provider connection. The
// tenant CA signs the ML-DSA primary and device. The stored P-256 Lite leaf is
// offered too, but a board that verifies ML-DSA, as Go's TLS server does, must
// still get the primary.
func TestLocalLiteDeviceInfoUsesTenantPrimaryIdentity(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cached      bool
		stallIssuer bool
		fallback    bool
		override    bool
		wrongCA     bool
	}{
		{name: "ML-DSA tenant primary with stalled Lite issuer", stallIssuer: true},
		{name: "prefer ML-DSA primary over stored Lite leaf", cached: true},
		{name: "automatic Lite fallback sends one leaf", cached: true, fallback: true},
		{name: "explicit identity override preserves device trust", override: true},
		{name: "reject unrelated device authority", cached: true, wrongCA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WENDY_LITE_OPERATOR_CERT", "")
			t.Setenv("WENDY_LITE_OPERATOR_KEY", "")
			t.Setenv(cloudaccess.RenewEndpointEnv, "")
			t.Setenv("WENDY_SECRET_STORE", "file")

			auth, serverTLS := localLiteTestPKI(t)
			liteIdentity, liteTLS := liteRelayTestPKI(t)
			if tc.cached {
				auth.LiteCertificate = liteIdentity[0].PemCertificate + liteIdentity[0].PemCertificateChain
				auth.LitePrivateKey = liteIdentity[0].PemPrivateKey
			}
			if tc.stallIssuer {
				previous := providers.LiteTransport.Leaf
				t.Cleanup(func() { providers.LiteTransport.Leaf = previous })
				providers.LiteTransport.Leaf = func(ctx context.Context, _ *config.AuthConfig) (config.CertificateInfo, error) {
					t.Error("requested a Lite credential for a primary-capable board")
					<-ctx.Done()
					return config.CertificateInfo{}, ctx.Err()
				}
			}
			presented := auth.Certificates[0]
			if tc.fallback || tc.override {
				presented = liteIdentity[0]
				serverTLS.ClientCAs = liteTLS.ClientCAs
			}
			if tc.fallback {
				// Surplus cached material must never be sent with the pinned Lite leaf.
				auth.LiteCertificate += auth.Certificates[0].PemCertificate
			}
			if tc.override {
				dir := t.TempDir()
				certPath, keyPath := filepath.Join(dir, "operator.pem"), filepath.Join(dir, "operator-key.pem")
				if err := os.WriteFile(certPath, []byte(presented.PemCertificate+presented.PemCertificateChain), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keyPath, []byte(presented.PemPrivateKey), 0600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("WENDY_LITE_OPERATOR_CERT", certPath)
				t.Setenv("WENDY_LITE_OPERATOR_KEY", keyPath)
			}
			if tc.wrongCA {
				auth.Certificates[0].PemCertificateChain = liteIdentity[0].PemCertificateChain
			}
			setTempConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})

			clientLeaf, _ := pem.Decode([]byte(presented.PemCertificate))
			clientCA, _ := pem.Decode([]byte(presented.PemCertificateChain))
			serverTLS.VerifyConnection = func(state tls.ConnectionState) error {
				// Self-signed roots stay in the verifier's trust pool, not on the wire.
				if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, clientLeaf.Bytes) {
					return fmt.Errorf("LAN mTLS did not present only the selected tenant operator leaf")
				}
				if len(state.VerifiedChains) == 0 || len(state.VerifiedChains[0]) != 2 || !bytes.Equal(state.VerifiedChains[0][1].Raw, clientCA.Bytes) {
					return fmt.Errorf("LAN mTLS did not verify the selected operator authority")
				}
				return nil
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { listener.Close() })
			serverDone := make(chan error, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					serverDone <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				serverDone <- serveLocalLiteDeviceInfo(tls.Server(conn, serverTLS))
			}()
			host, port, err := net.SplitHostPort(listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			device := models.ExternalDevice{ConnectionInfo: map[string]string{
				"type": "LAN", "ip": host, "port": port, "mtls": "true",
				"tenantId": liteTestTenant, "deviceId": "00aa11bb", "enrolledDeviceId": liteTestAssetID,
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			info, err := (&providers.MicroWendyProvider{}).GetDeviceInfo(ctx, device)
			if tc.wrongCA {
				if err == nil {
					t.Fatalf("expected device trust verification failure, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("GetDeviceInfo: %v", err)
			}
			if info.OS != "wendy-lite" || info.OSVersion != "0.9.1" || info.DeviceType != "esp32c6" {
				t.Fatalf("GetDeviceInfo = %+v, want the LAN board's response", info)
			}
			if err := <-serverDone; err != nil {
				t.Fatalf("LAN device: %v", err)
			}
		})
	}
}

// A board that cannot verify the ML-DSA primary gets only the P-256 Lite leaf; one that can keeps the primary. Go's TLS server always advertises
// ML-DSA, so the board's CertificateRequest is built here.
func TestLiteDeviceTLSConfigPicksCertificateForBoard(t *testing.T) {
	auth, _ := localLiteTestPKI(t)
	primaryInfo := auth.Certificates[0]
	pair := func(info config.CertificateInfo) tls.Certificate {
		t.Helper()
		cert, err := certs.TLSKeyPair(info.PemCertificate, info.PemCertificateChain, info.PemPrivateKey)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	primary := pair(primaryInfo)
	leafInfo, _ := liteRelayTestPKIForPrincipal(t, primaryInfo.PrincipalURI)
	leaf := pair(leafInfo[0])
	classical := &tls.CertificateRequestInfo{Version: tls.VersionTLS13, SignatureSchemes: []tls.SignatureScheme{
		tls.ECDSAWithP256AndSHA256, tls.ECDSAWithP384AndSHA384, tls.PSSWithSHA256, tls.PKCS1WithSHA256}}
	mldsa := &tls.CertificateRequestInfo{Version: tls.VersionTLS13, SignatureSchemes: []tls.SignatureScheme{
		tls.MLDSA65, tls.ECDSAWithP256AndSHA256}}
	resolve := func(cert tls.Certificate) literelay.LiteOperatorLeaf {
		return func(context.Context) (tls.Certificate, error) { return cert, nil }
	}
	for _, tc := range []struct {
		name     string
		fallback literelay.LiteOperatorLeaf
		request  *tls.CertificateRequestInfo
		want     tls.Certificate
	}{
		{name: "classical board gets the Lite leaf", fallback: resolve(leaf), request: classical, want: leaf},
		{name: "ML-DSA board keeps the primary", fallback: resolve(leaf), request: mldsa, want: primary},
		{name: "without a Lite leaf the primary stays", request: classical, want: primary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := literelay.DeviceTLSConfig(context.Background(), primary, primaryInfo.PemCertificateChain, liteTestAssetID, nil, tc.fallback)
			if err != nil {
				t.Fatal(err)
			}
			got, err := cfg.GetClientCertificate(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Certificate) == 0 || !bytes.Equal(got.Certificate[0], tc.want.Certificate[0]) {
				t.Fatal("presented the wrong operator certificate")
			}
			if bytes.Equal(tc.want.Certificate[0], leaf.Certificate[0]) && len(got.Certificate) != 1 {
				t.Fatalf("Lite leaf sent with %d certificates, want 1", len(got.Certificate))
			}
		})
	}
	issuerErr := errors.New("issuer unavailable")
	failLookup := func(context.Context) (tls.Certificate, error) { return tls.Certificate{}, issuerErr }
	cfg, err := literelay.DeviceTLSConfig(context.Background(), primary, primaryInfo.PemCertificateChain, liteTestAssetID, nil, failLookup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.GetClientCertificate(classical); !errors.Is(err, issuerErr) {
		t.Fatalf("classical fallback lookup error = %v, want %v", err, issuerErr)
	}
	otherInfo, _ := liteRelayTestPKIForPrincipal(t, "spiffe://wendy.sh/tenant/"+liteTestTenant+"/operator/other")
	cfg, err = literelay.DeviceTLSConfig(context.Background(), primary, primaryInfo.PemCertificateChain, liteTestAssetID, nil, resolve(pair(otherInfo[0])))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.GetClientCertificate(classical); err == nil {
		t.Fatal("accepted a Lite leaf for another operator")
	}
}

// liteconnect.LocalLeaf returns the stored leaf without asking pki-core (the session
// has no OAuth issuer to ask), and none when an explicit identity is set.
func TestLocalLiteLeafUsesStoredLeafUnlessOverridden(t *testing.T) {
	t.Setenv("WENDY_LITE_OPERATOR_CERT", "")
	t.Setenv("WENDY_LITE_OPERATOR_KEY", "")
	auth, _ := localLiteTestPKI(t)
	leafInfo, _ := liteRelayTestPKIForPrincipal(t, auth.Certificates[0].PrincipalURI)
	auth.LiteCertificate = leafInfo[0].PemCertificate + leafInfo[0].PemCertificateChain
	auth.LitePrivateKey = leafInfo[0].PemPrivateKey
	got, err := liteconnect.LocalLeaf(context.Background(), auth)
	if err != nil || got.PemCertificate != leafInfo[0].PemCertificate || got.PemPrivateKey != leafInfo[0].PemPrivateKey {
		t.Fatalf("liteconnect.LocalLeaf = %q, %v; want the stored Lite leaf", got.PemCertificate, err)
	}
	t.Setenv("WENDY_LITE_OPERATOR_CERT", "operator.pem")
	t.Setenv("WENDY_LITE_OPERATOR_KEY", "operator-key.pem")
	if got, err := liteconnect.LocalLeaf(context.Background(), auth); err != nil || got.PemCertificate != "" {
		t.Fatalf("liteconnect.LocalLeaf with an explicit identity = %q, %v; want none", got.PemCertificate, err)
	}
}

func TestLocalLiteIdentityRejectsExpiredPrimary(t *testing.T) {
	t.Setenv(cloudaccess.RenewEndpointEnv, "")
	auth := localLiteTestSession(t, "unused device CA", time.Now().Add(-time.Minute))
	keyPEM, key := newP256KeyPEM(t)
	auth.LiteCertificate = liteLeafPEM(t, key, auth.Certificates[0].PrincipalURI, time.Now().Add(time.Hour), true)
	auth.LitePrivateKey = keyPEM
	_, _, err := liteconnect.LocalIdentity(context.Background(), auth)
	if !errors.Is(err, cloudaccess.ErrCertExpired) {
		t.Fatalf("liteconnect.LocalIdentity = %v, want expired primary rejection despite valid cached Lite leaf", err)
	}
}

func TestLocalLiteIdentityHonorsCancellation(t *testing.T) {
	t.Setenv(cloudaccess.RenewEndpointEnv, "")
	auth := localLiteTestSession(t, "unused device CA", time.Now().Add(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := liteconnect.LocalIdentity(ctx, auth)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("liteconnect.LocalIdentity = %v, want context.Canceled before resolving the operator certificate", err)
	}
}

func localLiteTestPKI(t *testing.T) (*config.AuthConfig, *tls.Config) {
	t.Helper()
	return localLiteTestPKIForTenant(t, liteTestTenant)
}

// localLiteTestPKIForTenant is localLiteTestPKI with the device certificate
// naming deviceTenant; the operator stays in liteTestTenant.
func localLiteTestPKIForTenant(t *testing.T, deviceTenant string) (*config.AuthConfig, *tls.Config) {
	t.Helper()
	_, caKey := newP256KeyPEM(t)
	ca := &x509.Certificate{
		Subject:      pkix.Name{CommonName: "Test primary CA"},
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	auth := localLiteTestSession(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})), ca.NotAfter)
	primary, err := certs.ParseCertsFromPEM([]byte(auth.Certificates[0].PemCertificate))
	if err != nil {
		t.Fatal(err)
	}
	// Reissue the ML-DSA operator leaf under the same tenant CA as the device.
	primary[0].SignatureAlgorithm = x509.ECDSAWithSHA256
	primaryDER, err := x509.CreateCertificate(rand.Reader, primary[0], ca, primary[0].PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	auth.Certificates[0].PemCertificate = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: primaryDER}))
	_, deviceKey := newP256KeyPEM(t)
	deviceURI, err := url.Parse("spiffe://wendy.sh/tenant/" + deviceTenant + "/device/" + liteTestAssetID)
	if err != nil {
		t.Fatal(err)
	}
	device := &x509.Certificate{
		SerialNumber: big.NewInt(3), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		URIs: []*url.URL{deviceURI},
	}
	deviceDER, err := x509.CreateCertificate(rand.Reader, device, ca, deviceKey.Public(), caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return auth, &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{deviceDER}, PrivateKey: deviceKey}},
		ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert,
	}
}

func localLiteTestSession(t *testing.T, deviceTrust string, primaryExpiry time.Time) *config.AuthConfig {
	t.Helper()
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	principal := "spiffe://wendy.sh/tenant/" + liteTestTenant + "/operator/test"
	return &config.AuthConfig{Name: "local-lite-test", Certificates: []config.CertificateInfo{{
		PrincipalURI: principal, PemPrivateKey: keyPEM,
		PemCertificate: liteLeafPEM(t, key, principal, primaryExpiry, false), PemCertificateChain: deviceTrust,
	}}}
}

// Serve only the WendyCom handshake and device-info command, preserving the
// client's framing so the test covers the normal provider and protocol path.
func serveLocalLiteDeviceInfo(conn *tls.Conn) error {
	if err := conn.Handshake(); err != nil {
		return err
	}
	for {
		header := make([]byte, 8)
		if _, err := io.ReadFull(conn, header); err != nil {
			return err
		}
		body := make([]byte, binary.BigEndian.Uint16(header[6:8]))
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		request := &wendypb.WendyComMessage{}
		if err := proto.Unmarshal(body, request); err != nil {
			return err
		}
		done := false
		var reply *wendypb.WendyComMessage
		switch {
		case request.GetHandshake() != nil:
			reply = request
		case request.GetCommand().GetGetDeviceInfo() != nil:
			done = true
			reply = &wendypb.WendyComMessage{Msg: &wendypb.WendyComMessage_Response{Response: &wendypb.WendyComResponse{
				RequestId: request.GetCommand().GetRequestId(),
				Data: &wendypb.WendyComResponse_DeviceInfo{DeviceInfo: &wendypb.WendyComDeviceInfo{
					Os: "wendy-lite", OsVersion: "0.9.1", CpuArchitecture: "riscv32", Target: "esp32c6",
				}},
			}}}
		default:
			return fmt.Errorf("unexpected WendyCom request")
		}
		body, err := proto.Marshal(reply)
		if err != nil {
			return err
		}
		binary.BigEndian.PutUint16(header[6:8], uint16(len(body)))
		if _, err := conn.Write(append(header, body...)); err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}
