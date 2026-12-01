package bluetooth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

type managementContainers struct{ stopped atomic.Int32 }

func (*managementContainers) ListContainers(context.Context) ([]*agentpb.AppContainer, error) {
	return nil, nil
}
func (m *managementContainers) StopContainer(context.Context, string) error {
	m.stopped.Add(1)
	return nil
}
func (*managementContainers) DeleteContainer(context.Context, string, bool) error { return nil }

const (
	managementTestTenant   = "11111111-1111-4111-8111-111111111111"
	managementTestOperator = "spiffe://wendy.sh/tenant/" + managementTestTenant + "/operator/alice"
)

// managementTestConfigs returns, under one test CA, the production operator-only
// listener configuration and a client configuration that presents the given
// principal to that listener.
func managementTestConfigs(t *testing.T) (server func(interceptor.OrgMode) *tls.Config, client func(principal, commonName string) *tls.Config) {
	t.Helper()
	const serverPrincipal = "spiffe://wendy.sh/tenant/" + managementTestTenant + "/device/33333333-3333-4333-8333-333333333333"
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "management test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, rootKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	root, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}))
	var serial int64 = 1
	mint := func(principal, commonName string) (string, string) {
		t.Helper()
		serial++
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(principal)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: commonName},
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
			BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, URIs: []*url.URL{u}}
		der, err := x509.CreateCertificate(rand.Reader, leaf, root, key.Public(), rootKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	}
	serverCert, serverKey := mint(serverPrincipal, "target")
	want, err := meshid.DeviceFromPrincipal(serverPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	server = func(mode interceptor.OrgMode) *tls.Config {
		t.Helper()
		config, err := mtls.NewOperatorTLSConfig(serverCert, rootPEM, serverKey, zap.NewNop(), time.Time{}, mode)
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	client = func(principal, commonName string) *tls.Config {
		t.Helper()
		clientCert, clientKey := mint(principal, commonName)
		// Use the production peer verifier while retaining exact target pinning.
		config, err := mtls.NewClientTLSConfigExpectingDevice(serverCert, rootPEM, serverKey, zap.NewNop(), want)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair([]byte(clientCert), []byte(clientKey))
		if err != nil {
			t.Fatal(err)
		}
		config.Certificates = []tls.Certificate{pair}
		return config
	}
	return server, client
}

// Exercise the actual TLS configuration and command loop used by the L2CAP
// listener over TCP. Radio framing is unchanged; no hardware is needed here.
func TestManagementStreamRequiresOperatorBeforeDispatch(t *testing.T) {
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	for _, mode := range []interceptor.OrgMode{interceptor.OrgModeStrict, interceptor.OrgModeGrace, interceptor.OrgModeOff} {
		for _, tc := range []struct {
			name, principal, cn string
			allowed             bool
		}{
			{"operator", managementTestOperator, "operator", true},
			{"device", "spiffe://wendy.sh/tenant/" + managementTestTenant + "/device/44444444-4444-4444-8444-444444444444", "device", false},
			{"device with user CN", "spiffe://wendy.sh/tenant/" + managementTestTenant + "/device/44444444-4444-4444-8444-444444444444", "wendy/user/alice", false},
			{"signer", "spiffe://wendy.sh/tenant/" + managementTestTenant + "/signer/publisher", "signer", false},
			{"foreign operator", "spiffe://wendy.sh/tenant/22222222-2222-4222-8222-222222222222/operator/alice", "operator", false},
		} {
			t.Run(mode.String()+"/"+tc.name, func(t *testing.T) {
				serverConfig := serverConfigFor(mode)
				clientConfig := clientConfigFor(tc.principal, tc.cn)
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				containers := &managementContainers{}
				done := make(chan struct{})
				go func() {
					defer close(done)
					raw, err := listener.Accept()
					if err != nil {
						return
					}
					serveManagementStream(ctx, raw, zap.NewNop(), NewDispatcher(nil, containers, nil, nil), serverConfig, &managementHandshakes{limit: 1, firstFlight: 5 * time.Second, timeout: 5 * time.Second})
				}()
				defer func() { cancel(); listener.Close(); <-done }()
				raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				conn := tls.Client(raw, clientConfig)
				_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
				err = conn.HandshakeContext(ctx)
				if err == nil {
					command := &agentpb.BluetoothCommand{Command: &agentpb.BluetoothCommand_AppsStop{AppsStop: &agentpb.AppsStopCommand{AppName: "test-app"}}}
					payload, marshalErr := proto.Marshal(command)
					if marshalErr != nil {
						t.Fatal(marshalErr)
					}
					err = writeFrameToConn(conn, payload)
					if err == nil {
						_, err = readMessageFromConn(conn)
					}
				}
				if (err == nil) != tc.allowed {
					t.Fatalf("command error=%v, allowed=%v", err, tc.allowed)
				}
				if got := containers.stopped.Load(); got != map[bool]int32{true: 1, false: 0}[tc.allowed] {
					t.Fatalf("stop called %d times", got)
				}
			})
		}
	}
}

// serveManagementPipe runs the listener's loop on one end of a pipe and returns
// the peer's end. done closes when the loop returns.
func serveManagementPipe(t *testing.T, serverConfig *tls.Config, handshakes *managementHandshakes) (peer net.Conn, done <-chan struct{}) {
	t.Helper()
	server, peer := net.Pipe()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		serveManagementStream(context.Background(), server, zap.NewNop(), NewDispatcher(nil, nil, nil, nil), serverConfig, handshakes)
	}()
	t.Cleanup(func() { peer.Close(); <-returned })
	return peer, returned
}

// expectManagementChannelClosed fails unless the listener closes the channel.
func expectManagementChannelClosed(t *testing.T, peer net.Conn, done <-chan struct{}) {
	t.Helper()
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("channel read = %v, want EOF", err)
	}
	<-done
}

// waitForPendingHandshakes waits until want channels are still authenticating.
func waitForPendingHandshakes(t *testing.T, handshakes *managementHandshakes, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		handshakes.mu.Lock()
		got := len(handshakes.pending)
		handshakes.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d pending handshakes, want %d", got, want)
		}
	}
}

// managementOperator connects an operator to the listener's loop over TCP
// loopback, which buffers the handshake flights, and returns a function that
// sends one command and waits for its answer.
func managementOperator(t *testing.T, serverConfig, clientConfig *tls.Config, handshakes *managementHandshakes, containers *managementContainers) (stop func() error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		raw, err := listener.Accept()
		if err != nil {
			return
		}
		serveManagementStream(ctx, raw, zap.NewNop(), NewDispatcher(nil, containers, nil, nil), serverConfig, handshakes)
	}()
	t.Cleanup(func() { cancel(); listener.Close(); <-done })
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	conn := tls.Client(raw, clientConfig)
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	payload, err := proto.Marshal(&agentpb.BluetoothCommand{Command: &agentpb.BluetoothCommand_AppsStop{AppsStop: &agentpb.AppsStopCommand{AppName: "test-app"}}})
	if err != nil {
		t.Fatal(err)
	}
	return func() error {
		if err := writeFrameToConn(conn, payload); err != nil {
			return err
		}
		_, err := readMessageFromConn(conn)
		return err
	}
}

// A channel that has not authenticated is closed when its peer has delivered
// nothing by the first-flight deadline, or has not finished by the handshake
// deadline. Each case leaves the other bound out of reach.
func TestManagementStreamClosesChannelsThatDoNotAuthenticate(t *testing.T) {
	const bound = 50 * time.Millisecond
	serverConfigFor, _ := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	for name, handshakes := range map[string]*managementHandshakes{
		"silent at the first-flight deadline":  {limit: 1, firstFlight: bound, timeout: time.Hour},
		"unfinished at the handshake deadline": {limit: 1, firstFlight: time.Hour, timeout: bound},
	} {
		t.Run(name, func(t *testing.T) {
			peer, done := serveManagementPipe(t, serverConfig, handshakes)
			expectManagementChannelClosed(t, peer, done)
			waitForPendingHandshakes(t, handshakes, 0)
		})
	}

	t.Run("started handshake outlives the first-flight deadline", func(t *testing.T) {
		peer, _ := serveManagementPipe(t, serverConfig, &managementHandshakes{limit: 1, firstFlight: bound, timeout: time.Hour})
		_ = peer.SetWriteDeadline(time.Now().Add(5 * time.Second))
		// The start of a TLS record: the listener keeps waiting for the rest.
		if _, err := peer.Write([]byte{0x16}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * bound)
		if _, err := peer.Write([]byte{0x03}); err != nil {
			t.Fatalf("started handshake closed at the first-flight deadline: %v", err)
		}
	})
}

// With every pending slot held by silent peers, an operator's channel ends the
// oldest of them, completes its handshake and gets a command answered.
func TestManagementStreamAdmitsOperatorWhilePendingSlotsAreHeld(t *testing.T) {
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	// Both deadlines are out of reach, so only a newer channel ends a pending one.
	handshakes := &managementHandshakes{limit: 2, firstFlight: time.Hour, timeout: time.Hour}
	oldest, oldestDone := serveManagementPipe(t, serverConfig, handshakes)
	waitForPendingHandshakes(t, handshakes, 1)
	serveManagementPipe(t, serverConfig, handshakes)
	waitForPendingHandshakes(t, handshakes, 2)

	stop := managementOperator(t, serverConfig, clientConfigFor(managementTestOperator, "operator"), handshakes, &managementContainers{})
	if err := stop(); err != nil {
		t.Fatalf("operator not served while pending slots were held: %v", err)
	}
	expectManagementChannelClosed(t, oldest, oldestDone)
	// The newer silent peer keeps its slot; the operator's session holds none.
	waitForPendingHandshakes(t, handshakes, 1)
}

// An authenticated session is no longer pending and is not ended by the
// deadlines that bounded its handshake.
func TestManagementStreamSessionOutlivesHandshakeBounds(t *testing.T) {
	const bound = 500 * time.Millisecond
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	containers := &managementContainers{}
	handshakes := &managementHandshakes{limit: 1, firstFlight: bound, timeout: bound}
	stop := managementOperator(t, serverConfigFor(interceptor.OrgModeStrict), clientConfigFor(managementTestOperator, "operator"), handshakes, containers)

	// An answer proves the listener has finished the handshake.
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	waitForPendingHandshakes(t, handshakes, 0)
	time.Sleep(bound + bound/2)
	if err := stop(); err != nil {
		t.Fatalf("session ended with its handshake bounds: %v", err)
	}
	if got := containers.stopped.Load(); got != 2 {
		t.Fatalf("stop called %d times", got)
	}
}
