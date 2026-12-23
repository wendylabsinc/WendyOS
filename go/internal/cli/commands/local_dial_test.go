package commands

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/cli/closedtest"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/localkey"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

type localVersionAgent struct {
	agentpb.UnimplementedWendyAgentServiceServer
}

func (localVersionAgent) GetAgentVersion(context.Context, *agentpb.GetAgentVersionRequest) (*agentpb.GetAgentVersionResponse, error) {
	return &agentpb.GetAgentVersionResponse{Version: "test"}, nil
}

// closedDir is an agent config dir whose access file closes the device with
// owner as its first owner.
func closedDir(t *testing.T, owner crypto.Signer) string {
	t.Helper()
	dir := t.TempDir()
	keys, err := trustedkeys.Open(filepath.Join(dir, trustedkeys.FileName))
	if err != nil {
		t.Fatal(err)
	}
	spki, err := localkey.PublicKeyDER(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Close(spki, "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// startLocalOnlyAgent runs a Closed device (the agent's real key listener,
// role check and access service) with owner as its only key, and returns
// the address discovery advertises: the plaintext port.
func startLocalOnlyAgent(t *testing.T, owner crypto.Signer) string {
	t.Helper()
	return closedtest.Start(t, closedDir(t, owner)).Addr
}

// startEnrolledAgent serves a certificate naming a tenant identity, as a
// cloud-enrolled device does.
func startEnrolledAgent(t *testing.T) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	u, _ := url.Parse("urn:wendy:org:7:asset:9")
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "enrolled"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		URIs:         []*url.URL{u},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		ClientAuth:   tls.RequireAnyClientCert,
	})))
	agentpb.RegisterWendyAgentServiceServer(srv, localVersionAgent{})
	return serveTest(t, srv)
}

func serveTest(t *testing.T, srv *grpc.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln) //nolint:errcheck
	t.Cleanup(srv.Stop)
	return ln.Addr().String()
}

// useLocalKey installs this computer's local operator key for the test.
func useLocalKey(t *testing.T) crypto.Signer {
	t.Helper()
	key, err := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	if err != nil {
		t.Fatal(err)
	}
	orig := localOperatorKeyFn
	localOperatorKeyFn = func() (crypto.Signer, error) { return key, nil }
	t.Cleanup(func() { localOperatorKeyFn = orig })
	return key
}

func forbidPlaintext(t *testing.T) {
	t.Helper()
	orig := plaintextConnectFn
	plaintextConnectFn = func(context.Context, string) (*grpcclient.AgentConnection, error) {
		t.Error("ladder fell back to plaintext")
		return nil, errors.New("plaintext forbidden")
	}
	t.Cleanup(func() { plaintextConnectFn = orig })
}

func ladderCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestLadderDialsLocalOnlyDeviceWithLocalKey(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	addr := startLocalOnlyAgent(t, owner)

	// With and without cloud certificates: the cloud rung fails against the
	// device's self-signed certificate and the local key carries the dial.
	for _, certs := range [][]config.CertificateInfo{nil, {selfSignedCLICert(t, 7)}} {
		conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), certs)
		if err != nil {
			t.Fatalf("certs=%d: ladder: %v", len(certs), err)
		}
		if !conn.IsLocalOperator || !conn.IsMTLS {
			t.Fatalf("certs=%d: connection is not the local-operator one", len(certs))
		}
		conn.Close()
	}
	store, err := openLocalPinStoreFn()
	if err != nil {
		t.Fatal(err)
	}
	if !store.Has(devicepin.LocalPinKey("box")) {
		t.Fatal("device key not pinned on first contact")
	}
}

func TestLadderRefusesWhenLocalKeyNotTrusted(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	other, _ := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	addr := startLocalOnlyAgent(t, other)
	mine := useLocalKey(t)

	_, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if !errors.Is(err, errProvisionedAgentUnauthorized) {
		t.Fatalf("err = %v, want an unauthorized refusal", err)
	}
	fp, _ := localkey.Fingerprint(mine)
	for _, want := range []string{"is Closed", fp, "wendy device keys add", "wendy auth local-key show"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %q: %v", want, err)
		}
	}
}

// A logged-in user whose key a Closed device does not trust gets the
// ask-an-owner refusal, not the cloud certificate's clock advice.
func TestLadderRefusesUntrustedLocalKeyWithCloudCertStored(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	other, _ := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	addr := startLocalOnlyAgent(t, other)
	useLocalKey(t)

	_, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if !errors.Is(err, errProvisionedAgentUnauthorized) || !strings.Contains(err.Error(), "wendy device keys add") {
		t.Fatalf("err = %v, want the ask-an-owner refusal", err)
	}
}

// A Closed device whose owner opened the keyless apps set: a computer whose
// key it does not trust gets the plaintext connection, and only that set.
func TestLadderUsesKeylessSetWhenKeyNotTrusted(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	other, _ := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	dir := closedDir(t, other)
	keys, _ := trustedkeys.Open(filepath.Join(dir, trustedkeys.FileName))
	if err := keys.SetKeylessApps(true, keys.List()[0].Fingerprint()); err != nil {
		t.Fatal(err)
	}
	addr := closedtest.Start(t, dir).Addr
	useLocalKey(t)

	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if err != nil {
		t.Fatalf("ladder: %v", err)
	}
	defer conn.Close()
	if conn.IsMTLS || conn.IsLocalOperator {
		t.Fatal("want the plaintext keyless connection")
	}
	if _, err := agentpbv2.NewWendyAccessServiceClient(conn.Conn).ListTrustedKeys(ladderCtx(t), &agentpbv2.ListTrustedKeysRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ListTrustedKeys without a key = %v, want PermissionDenied", err)
	}
}

// An Open device has no key port: the ladder uses plaintext and pins nothing.
func TestLadderOpenDeviceUsesPlaintext(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	useLocalKey(t)
	addr := closedtest.Start(t, t.TempDir()).Addr

	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if err != nil {
		t.Fatalf("ladder: %v", err)
	}
	defer conn.Close()
	if conn.IsMTLS {
		t.Fatal("want plaintext for an Open device")
	}
	// Nothing authenticated it, signed out as much as signed in.
	if !conn.UnverifiedPlaintext() {
		t.Fatal("a signed-out plaintext connection is not marked unverified")
	}
	if store, _ := openLocalPinStoreFn(); store.Has(devicepin.LocalPinKey("box")) {
		t.Fatal("an Open device's name was pinned")
	}
}

// Enrolled: the cloud identity is used; the local rung never runs.
func TestLadderUsesCloudIdentityFirst(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	cloudConn := grpcclient.NewFromConn(nil)
	stubMTLSCandidate(t, func(context.Context, *mtlsWalk, string, bool) (*grpcclient.AgentConnection, error) {
		return cloudConn, nil
	})
	orig := dialLocalOperatorFn
	dialLocalOperatorFn = func(context.Context, dialTarget, []string) (*grpcclient.AgentConnection, localDialResult, error) {
		t.Error("local rung ran although the cloud identity connected")
		return nil, localDialResult{}, nil
	}
	t.Cleanup(func() { dialLocalOperatorFn = orig })

	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", "127.0.0.1:50051"), []config.CertificateInfo{selfSignedCLICert(t, 7)})
	if err != nil || conn != cloudConn {
		t.Fatalf("ladder = (%v, %v), want the cloud connection", conn, err)
	}
}

func TestLadderEnrolledDeviceWithoutCloudLoginRefuses(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	useLocalKey(t)
	addr := startEnrolledAgent(t)

	_, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if !errors.Is(err, errProvisionedAgentUnauthorized) || !strings.Contains(err.Error(), "wendy auth login") {
		t.Fatalf("err = %v, want a refusal naming wendy auth login", err)
	}
}

func TestLadderNeverReachesLocallyPinnedDeviceInTheClear(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	addr := startLocalOnlyAgent(t, owner)
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	// Same name, nothing listening now.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", dead), nil)
	if !errors.Is(err, errNoAuthenticatedEndpoint) {
		t.Fatalf("err = %v, want no-authenticated-endpoint refusal", err)
	}
}

func TestLadderRefusesChangedLocalDeviceKey(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", startLocalOnlyAgent(t, owner)), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", startLocalOnlyAgent(t, owner)), nil)
	if !errors.Is(err, errDeviceIdentityRefused) || !strings.Contains(err.Error(), "wendy device unpin box") {
		t.Fatalf("err = %v, want an identity refusal naming wendy device unpin", err)
	}
}

// A name pinned to a cloud-enrolled identity that now answers as a locally
// owned device is the identity change the pin exists to catch.
func TestLadderRefusesCloudPinnedHostAnsweringAsLocalDevice(t *testing.T) {
	owner := useLocalKey(t)
	addr := startLocalOnlyAgent(t, owner)
	host, _, _ := net.SplitHostPort(addr)
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		host: {OrgID: 7, CloudGRPC: "cloud.example:443", AssetID: "9"},
	}})
	setPinCache(t)
	forbidPlaintext(t)

	_, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget(host, addr), nil)
	if !errors.Is(err, errDeviceIdentityRefused) {
		t.Fatalf("err = %v, want an identity refusal", err)
	}
}

// `wendy device unpin <name>`, the step the changed-key refusal names, clears
// the local device key pin.
func TestUnpinClearsLocalDeviceKeyPin(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	store, err := openLocalPinStoreFn()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := localkey.Certificate(useLocalKey(t), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CheckLocal([]string{"box"}, cert.Leaf); err != nil {
		t.Fatal(err)
	}
	cleared := clearPinsGoverning(&config.Config{}, "box")
	if len(cleared) != 1 || cleared[0].Key != devicepin.LocalPinKey("box") {
		t.Fatalf("cleared = %+v", cleared)
	}
	if store, _ = openLocalPinStoreFn(); store.Has(devicepin.LocalPinKey("box")) {
		t.Fatal("local pin survived unpin")
	}
}

// Reviewer's scenario: a device that completes a verified local-operator
// handshake but then fails the version probe (here: no AgentService) must
// not be reached in plaintext on first contact.
func TestLadderNeverPlaintextAfterVerifiedLocalHandshake(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	dir := closedDir(t, owner)
	keys, _ := trustedkeys.Open(filepath.Join(dir, trustedkeys.FileName))
	certPEM, keyPEM, err := mtls.ClosedServerIdentity(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tlsCfg, err := mtls.NewTrustedKeyTLSConfig(certPEM, keyPEM, keys, trustedkeys.RoleViewer)
	if err != nil {
		t.Fatal(err)
	}
	addr := serveTest(t, grpc.NewServer(grpc.Creds(credentials.NewTLS(tlsCfg)))) // no AgentService registered

	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if !errors.Is(err, errNoAuthenticatedEndpoint) || !strings.Contains(err.Error(), "wendy device update") {
		t.Fatalf("err = %v, want a refusal naming the agent update", err)
	}
}

// An unusable local key (group-readable, or sudo before one exists) is named
// in the refusal instead of being swallowed.
func TestLadderNamesUnusableLocalKey(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", startLocalOnlyAgent(t, owner)), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	localOperatorKeyFn = func() (crypto.Signer, error) {
		return nil, errors.New("key.pem is accessible by group or others; run chmod 600 on it")
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", dead), nil)
	if err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("err = %v, want the key's own error", err)
	}
}

// Closed-device pins are per name dialled: an alias from the discovery cache
// (unauthenticated mDNS) neither refuses another name nor names its pin.
func TestLadderIgnoresLocalPinUnderAliases(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t, discoverycache.Entry{ID: "dev-1", DisplayName: "box-alias", Hostname: "box.local"})
	forbidPlaintext(t)
	owner := useLocalKey(t)
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box-alias", startLocalOnlyAgent(t, owner)), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	conn, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box.local", startLocalOnlyAgent(t, owner)), nil)
	if err != nil {
		t.Fatalf("another device key under a different name was refused through an alias: %v", err)
	}
	conn.Close()
}

// A name pinned to a cloud identity whose host now answers as a Closed device
// that refuses this computer's key is refused, never reached in plaintext.
func TestLadderRefusesCloudPinnedHostRefusingLocalKey(t *testing.T) {
	other, _ := localkey.LoadOrCreate(filepath.Join(t.TempDir(), localkey.FileName))
	addr := startLocalOnlyAgent(t, other)
	host, _, _ := net.SplitHostPort(addr)
	setTempConfig(t, &config.Config{DevicePins: map[string]config.DevicePin{
		host: {OrgID: 7, CloudGRPC: "cloud.example:443", AssetID: "9"},
	}})
	setPinCache(t)
	forbidPlaintext(t)
	useLocalKey(t)

	_, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget(host, addr), nil)
	if !errors.Is(err, errDeviceIdentityRefused) {
		t.Fatalf("err = %v, want an identity refusal", err)
	}
}

// A close without an alert after a verified handshake is anyone's to send (an
// on-path relay drops the connection), so it is no refusal and never leads to
// plaintext.
func TestLadderNeverReadsCloseAfterVerifiedLocalHandshakeAsKeyRefused(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	useLocalKey(t)
	certPEM, keyPEM, err := mtls.ClosedServerIdentity(t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := certs.TLSKeyPair(certPEM, "", keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAnyClientCert, NextProtos: []string{"h2"}}).Handshake()
				c.Close() // no alert: just gone
			}()
		}
	}()

	forbidPlaintext(t)
	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", ln.Addr().String()), nil)
	if !errors.Is(err, errNoAuthenticatedEndpoint) {
		t.Fatalf("err = %v, want a verified-device failure with no plaintext", err)
	}
}

// A Closed device this computer holds a key for stays a Closed row: the
// local-key connection is not cloud mTLS, so the row is not Provisioned and
// its advertised (plaintext) port is dialled as is.
func TestDiscoverRowOfClosedDeviceReachedWithLocalKey(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	host, portStr, _ := net.SplitHostPort(startLocalOnlyAgent(t, owner))
	port, _ := strconv.Atoi(portStr)
	dev := models.LANDevice{DisplayName: "box", IPAddress: host, Port: port, Access: "closed", IsWendyDevice: true}

	row, err := lanProber(ladderCtx(t), dev)
	if err != nil {
		t.Fatal(err)
	}
	if got := lanProvisionedDisplay(&row); got != "Closed" {
		t.Errorf("row shows %q, want Closed", got)
	}
	if got := lanAgentPort(row); got != port {
		t.Errorf("row dials port %d, want the advertised %d", got, port)
	}
}

func TestLadderRefusesInvalidLocalPinStore(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	dir, err := config.ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "known_devices.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", closedLoopbackAddr(t)), nil)
	if conn != nil {
		defer conn.Close()
	}
	if !errors.Is(err, errDeviceIdentityRefused) {
		t.Fatalf("expected a pin store refusal, got %v", err)
	}
}

// A damaged pin store does not block the cloud certificate, which its CA
// verifies. The local rung still refuses it (above).
func TestLadderTriesCloudCertificateWithInvalidLocalPinStore(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	dir, err := config.ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "known_devices.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	stubMTLSCandidate(t, func(context.Context, *mtlsWalk, string, bool) (*grpcclient.AgentConnection, error) {
		return &grpcclient.AgentConnection{IsMTLS: true}, nil
	})
	credentials := []config.CertificateInfo{selfSignedCLICert(t, 7)}
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", closedLoopbackAddr(t)), credentials)
	if err != nil || conn == nil || !conn.IsMTLS {
		t.Fatalf("cloud dial with a damaged pin store: conn=%v err=%v", conn, err)
	}
}

func TestLadderUsesSavedLocalKeyBeforeUnboundCloudIdentity(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	owner := useLocalKey(t)
	addr := startLocalOnlyAgent(t, owner)
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	stubMTLSCandidate(t, func(context.Context, *mtlsWalk, string, bool) (*grpcclient.AgentConnection, error) {
		t.Error("attempted an unbound cloud connection to a locally pinned name")
		return nil, nil
	})
	credentials := []config.CertificateInfo{selfSignedCLICert(t, 7)}
	conn, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), credentials)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if !conn.IsLocalOperator {
		t.Fatal("saved device key was not used")
	}

	_, _, err = dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", startEnrolledAgent(t)), credentials)
	if !errors.Is(err, errDeviceIdentityRefused) {
		t.Fatalf("expected refusal for different enrolled device, got %v", err)
	}
}

func TestCloudRosterCannotReplaceClosedKeyBeforeEnrollment(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	forbidPlaintext(t)
	addr := startLocalOnlyAgent(t, useLocalKey(t))
	prior, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("box", addr), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.Close()
	prior.DevicePinKey = "box"
	alias, _, err := dialAgentLadderWithCerts(ladderCtx(t), newDialTarget("old-name", addr), nil)
	if err != nil {
		t.Fatal(err)
	}
	alias.Close()

	if err := seedPinsFromCloudAssets([]*cloudpb.Asset{{Name: "box", Id: 42}}, 7, "cloud.test:443"); err != nil {
		t.Fatal(err)
	}
	target := newDialTarget("box", startEnrolledAgent(t))
	if target.Expected == nil || target.Expected.EntityID != "42" {
		t.Fatalf("roster did not seed expected identity: %+v", target.Expected)
	}
	credentials := []config.CertificateInfo{selfSignedCLICert(t, 7)}
	t.Run("roster alone", func(t *testing.T) {
		stubMTLSCandidate(t, func(context.Context, *mtlsWalk, string, bool) (*grpcclient.AgentConnection, error) {
			t.Error("attempted cloud authentication for a locally pinned name")
			return nil, nil
		})
		if _, _, err := dialAgentLadderWithCerts(ladderCtx(t), target, credentials); !errors.Is(err, errDeviceIdentityRefused) {
			t.Fatalf("expected a changed-identity refusal, got %v", err)
		}
	})

	if conn, matched, err := connectKnownCloudName(ladderCtx(t), "box", resolveConfig{}); conn != nil || matched || err != nil {
		t.Fatalf("cloud shortcut must defer to the pinned local device: conn=%v matched=%v err=%v", conn, matched, err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connectToPinnedCloudName(ladderCtx(t), cfg, "box"); !errors.Is(err, errNoAuthenticatedEndpoint) {
		t.Fatalf("cloud tunnel fallback ignored the saved local key: %v", err)
	}

	if err := saveEnrollmentBinding(prior, &config.AuthConfig{CloudGRPC: "cloud.test:443"}, target.Expected, "box"); err != nil {
		t.Fatal(err)
	}
	pins, err := openLocalPinStoreFn()
	if err != nil {
		t.Fatal(err)
	}
	if pins.Has(devicepin.LocalPinKey("box")) || !pins.Has(devicepin.LocalPinKey("old-name")) {
		t.Fatal("enrollment should retire only the name now bound to the cloud identity")
	}
	target = newDialTarget("box", target.Addr)
	stubMTLSCandidate(t, func(_ context.Context, walk *mtlsWalk, _ string, _ bool) (*grpcclient.AgentConnection, error) {
		if walk.target.Expected == nil || walk.target.Expected.EntityID != "42" {
			t.Errorf("cloud connection lost its asset binding: %+v", walk.target.Expected)
		}
		return &grpcclient.AgentConnection{IsMTLS: true}, nil
	})
	conn, _, err := dialAgentLadderWithCerts(ladderCtx(t), target, credentials)
	if err != nil || conn == nil || !conn.IsMTLS {
		t.Fatalf("cloud dial after verified enrollment: conn=%v err=%v", conn, err)
	}
}

func TestLocalKeyWarningStaysInTextCLI(t *testing.T) {
	setTempConfig(t, &config.Config{})
	setPinCache(t)
	t.Setenv("WENDY_AGENT_SOCKET", "")
	t.Setenv("WENDY_TLS_DEBUG", "")
	oldKey, oldJSON := localOperatorKeyFn, jsonOutput
	t.Cleanup(func() { localOperatorKeyFn, jsonOutput = oldKey, oldJSON })
	jsonOutput = false
	const path = "/private/test/operator.pem"
	attempts := 0
	localOperatorKeyFn = func() (crypto.Signer, error) {
		attempts++
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
	}

	ctx := ladderCtx(t)
	addr := closedtest.Start(t, t.TempDir()).Addr
	var conn *grpcclient.AgentConnection
	var err error
	native := captureStderr(t, func() {
		conn, _, err = DesktopConnectTarget(ctx, addr)
	})
	if err != nil || conn == nil || attempts != 1 {
		t.Fatalf("native dial failed or bypassed local key, attempts = %d, err = %v", attempts, err)
	}
	conn.Close()
	if native != "" {
		t.Errorf("native dial wrote to stderr: %q", native)
	}

	cli := captureStderr(t, func() {
		conn, err = connectWithAutoTLS(ctx, addr)
	})
	if err != nil || conn == nil {
		t.Fatalf("CLI dial failed: %v", err)
	}
	conn.Close()
	if !strings.Contains(cli, "local key was not used") || !strings.Contains(cli, path) {
		t.Errorf("missing local key warning in CLI stderr: %q", cli)
	}
}
