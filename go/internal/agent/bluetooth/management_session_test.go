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
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
					serveManagementStream(ctx, raw, "", zap.NewNop(), NewDispatcher(nil, containers, nil, nil), serverConfig, &managementHandshakes{limit: 1, idle: 5 * time.Second, timeout: 5 * time.Second})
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

// managementRecordStart begins a TLS record. The listener keeps waiting for
// the rest, so the handshake has started and stays pending.
var managementRecordStart = []byte{0x16}

// serveManagementPipe runs the listener's loop for peer on one end of a pipe
// and returns the other end. done closes when the loop returns.
func serveManagementPipe(t *testing.T, serverConfig *tls.Config, handshakes *managementHandshakes, peer string) (channel net.Conn, done <-chan struct{}) {
	t.Helper()
	server, channel := net.Pipe()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		serveManagementStream(context.Background(), server, peer, zap.NewNop(), NewDispatcher(nil, nil, nil, nil), serverConfig, handshakes)
	}()
	t.Cleanup(func() { channel.Close(); <-returned })
	return channel, returned
}

// deliverToManagement sends bytes on a pending channel, which must be open.
func deliverToManagement(t *testing.T, channel net.Conn, b []byte) {
	t.Helper()
	_ = channel.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := channel.Write(b); err != nil {
		t.Fatalf("pending channel is closed: %v", err)
	}
}

// expectManagementChannelClosed fails unless the listener closes the channel.
func expectManagementChannelClosed(t *testing.T, channel net.Conn, done <-chan struct{}) {
	t.Helper()
	_ = channel.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := channel.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("channel read = %v, want EOF", err)
	}
	<-done
}

// waitForPendingHandshakes waits until the pending handshakes are, oldest
// first, those of the given peers. "+" marks one whose peer has delivered bytes.
func waitForPendingHandshakes(t *testing.T, handshakes *managementHandshakes, want ...string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		handshakes.mu.Lock()
		got := make([]string, 0, len(handshakes.pending))
		for _, p := range handshakes.pending {
			peer := p.peer
			if p.delivered.Load() {
				peer += "+"
			}
			got = append(got, peer)
		}
		handshakes.mu.Unlock()
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending handshakes = %q, want %q", got, want)
		}
	}
}

// heldConn leaves its peer's bytes unread until released, which keeps a
// handshake in progress.
type heldConn struct {
	net.Conn
	released <-chan struct{}
}

func (c heldConn) Read(b []byte) (int, error) {
	<-c.released
	return c.Conn.Read(b)
}

// managementOperator connects an operator, arriving as peer, to the listener's
// loop over TCP loopback, which buffers the handshake flights. It returns a
// function that sends one command and waits for its answer. A non-nil hold
// keeps the operator's handshake in progress until it is closed.
func managementOperator(t *testing.T, serverConfig, clientConfig *tls.Config, handshakes *managementHandshakes, peer string, containers *managementContainers, hold <-chan struct{}) (stop func() error) {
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
		serveManagementStream(ctx, raw, peer, zap.NewNop(), NewDispatcher(nil, containers, nil, nil), serverConfig, handshakes)
	}()
	t.Cleanup(func() { cancel(); listener.Close(); <-done })
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	transport := raw
	if hold != nil {
		transport = heldConn{Conn: raw, released: hold}
	}
	conn := tls.Client(transport, clientConfig)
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

// A pending channel is closed once no bytes have moved for the no-progress
// deadline, and at the handshake deadline while bytes keep moving. The
// durations run on the test bubble's clock.
func TestManagementStreamClosesChannelsThatDoNotAuthenticate(t *testing.T) {
	const idle, timeout = 5 * time.Second, 30 * time.Second
	serverConfigFor, _ := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	// A record header that announces more bytes than any case delivers.
	record := []byte{0x16, 0x03, 0x01, 0x01, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	for _, tc := range []struct {
		name      string
		delivered int           // bytes before the peer stalls
		every     time.Duration // between them
		closed    time.Duration // when the listener closes the channel
	}{
		{"silent", 0, 0, idle},
		{"stalls after delivering bytes", 2, 2 * time.Second, 2*time.Second + idle},
		{"keeps delivering bytes", len(record), idle / 2, timeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handshakes := &managementHandshakes{limit: 1, idle: idle, timeout: timeout}
				start := time.Now()
				channel, done := serveManagementPipe(t, serverConfig, handshakes, "")
				// The reader notes when the listener closes the channel. It has
				// returned by then, so nothing sleeps past the end of the bubble.
				var open time.Duration
				closed := make(chan error, 1)
				go func() {
					_ = channel.SetReadDeadline(start.Add(2 * timeout))
					_, err := channel.Read(make([]byte, 1))
					open = time.Since(start)
					closed <- err
				}()
				for _, b := range record[:tc.delivered] {
					if _, err := channel.Write([]byte{b}); err != nil {
						break
					}
					time.Sleep(tc.every)
				}
				if err := <-closed; !errors.Is(err, io.EOF) {
					t.Fatalf("channel read = %v, want EOF", err)
				}
				<-done
				if open != tc.closed {
					t.Fatalf("channel closed after %v, want %v", open, tc.closed)
				}
				waitForPendingHandshakes(t, handshakes)
			})
		})
	}
}

// slowReader receives at most `most` bytes every `every`.
type slowReader struct {
	net.Conn
	every time.Duration
	most  int
}

func (c slowReader) Read(b []byte) (int, error) {
	time.Sleep(c.every)
	return c.Conn.Read(b[:min(len(b), c.most)])
}

// A flight the listener is still sending counts as progress: an operator that
// needs longer than the no-progress deadline to receive it is not closed.
func TestManagementStreamCountsFlightBeingSentAsProgress(t *testing.T) {
	const idle = 5 * time.Second
	synctest.Test(t, func(t *testing.T) {
		// Minted here so the certificates are valid on the bubble's clock.
		serverConfigFor, clientConfigFor := managementTestConfigs(t)
		handshakes := &managementHandshakes{limit: 1, idle: idle, timeout: time.Hour}
		channel, _ := serveManagementPipe(t, serverConfigFor(interceptor.OrgModeStrict), handshakes, "operator")
		// The operator's handshake returns once it has received and verified
		// the listener's whole flight.
		operator := tls.Client(slowReader{Conn: channel, every: idle / 5, most: handshakeWritePiece / 4}, clientConfigFor(managementTestOperator, "operator"))
		start := time.Now()
		if err := operator.Handshake(); err != nil {
			t.Fatalf("channel closed while the flight was being sent: %v", err)
		}
		if took := time.Since(start); took <= idle {
			t.Fatalf("flight took %v, which does not exceed the %v no-progress deadline", took, idle)
		}
	})
}

// With every pending slot held by silent peers, an operator's channel replaces
// the oldest of them, completes its handshake and gets a command answered.
func TestManagementStreamAdmitsOperatorWhileSilentPeersHoldEverySlot(t *testing.T) {
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	// Both deadlines are out of reach, so only another channel ends a pending one.
	handshakes := &managementHandshakes{limit: 2, idle: time.Hour, timeout: time.Hour}
	oldest, oldestDone := serveManagementPipe(t, serverConfig, handshakes, "a")
	waitForPendingHandshakes(t, handshakes, "a")
	serveManagementPipe(t, serverConfig, handshakes, "b")
	waitForPendingHandshakes(t, handshakes, "a", "b")

	stop := managementOperator(t, serverConfig, clientConfigFor(managementTestOperator, "operator"), handshakes, "operator", &managementContainers{}, nil)
	if err := stop(); err != nil {
		t.Fatalf("operator not served while silent peers held every slot: %v", err)
	}
	expectManagementChannelClosed(t, oldest, oldestDone)
	// The newer silent peer keeps its slot; the operator's session holds none.
	waitForPendingHandshakes(t, handshakes, "b")
}

// With every pending slot held by handshakes that have started, a newcomer is
// refused and none of them is closed.
func TestManagementStreamRefusesNewcomerWhileStartedHandshakesHoldEverySlot(t *testing.T) {
	serverConfigFor, _ := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	handshakes := &managementHandshakes{limit: 2, idle: time.Hour, timeout: time.Hour}
	first, _ := serveManagementPipe(t, serverConfig, handshakes, "a")
	deliverToManagement(t, first, managementRecordStart)
	waitForPendingHandshakes(t, handshakes, "a+")
	second, _ := serveManagementPipe(t, serverConfig, handshakes, "b")
	deliverToManagement(t, second, managementRecordStart)
	waitForPendingHandshakes(t, handshakes, "a+", "b+")

	newcomer, newcomerDone := serveManagementPipe(t, serverConfig, handshakes, "c")
	expectManagementChannelClosed(t, newcomer, newcomerDone)
	waitForPendingHandshakes(t, handshakes, "a+", "b+")
	deliverToManagement(t, first, []byte{0x03})
	deliverToManagement(t, second, []byte{0x03})
}

// An operator handshake that is in progress is not closed when silent
// newcomers arrive: they replace each other, and the operator then completes.
func TestManagementStreamKeepsStartedOperatorHandshakeWhenSilentNewcomersArrive(t *testing.T) {
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	handshakes := &managementHandshakes{limit: 2, idle: time.Hour, timeout: time.Hour}
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	stop := managementOperator(t, serverConfig, clientConfigFor(managementTestOperator, "operator"), handshakes, "operator", &managementContainers{}, hold)
	answered := make(chan error, 1)
	go func() { answered <- stop() }()
	waitForPendingHandshakes(t, handshakes, "operator+")

	silent, silentDone := serveManagementPipe(t, serverConfig, handshakes, "a")
	waitForPendingHandshakes(t, handshakes, "operator+", "a")
	serveManagementPipe(t, serverConfig, handshakes, "b")
	expectManagementChannelClosed(t, silent, silentDone)
	waitForPendingHandshakes(t, handshakes, "operator+", "b")

	release()
	if err := <-answered; err != nil {
		t.Fatalf("started operator handshake did not complete: %v", err)
	}
}

// A peer has one pending handshake, and only its own is replaced by its next
// channel. Channels whose peer is unknown share no key.
func TestManagementStreamLimitsPendingHandshakesPerPeer(t *testing.T) {
	serverConfigFor, _ := managementTestConfigs(t)
	serverConfig := serverConfigFor(interceptor.OrgModeStrict)
	pending := func() *managementHandshakes {
		return &managementHandshakes{limit: 4, idle: time.Hour, timeout: time.Hour}
	}

	t.Run("a peer's next channel replaces its own pending one only", func(t *testing.T) {
		handshakes := pending()
		first, firstDone := serveManagementPipe(t, serverConfig, handshakes, "a")
		deliverToManagement(t, first, managementRecordStart)
		waitForPendingHandshakes(t, handshakes, "a+")
		other, _ := serveManagementPipe(t, serverConfig, handshakes, "b")
		waitForPendingHandshakes(t, handshakes, "a+", "b")

		serveManagementPipe(t, serverConfig, handshakes, "a")
		expectManagementChannelClosed(t, first, firstDone)
		waitForPendingHandshakes(t, handshakes, "b", "a")
		deliverToManagement(t, other, managementRecordStart)
	})

	for name, peers := range map[string][2]string{
		"different peers each hold a pending handshake":    {"a", "b"},
		"channels with unknown peers do not share a limit": {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			handshakes := pending()
			first, _ := serveManagementPipe(t, serverConfig, handshakes, peers[0])
			waitForPendingHandshakes(t, handshakes, peers[0])
			second, _ := serveManagementPipe(t, serverConfig, handshakes, peers[1])
			waitForPendingHandshakes(t, handshakes, peers[0], peers[1])
			deliverToManagement(t, first, managementRecordStart)
			deliverToManagement(t, second, managementRecordStart)
			waitForPendingHandshakes(t, handshakes, peers[0]+"+", peers[1]+"+")
		})
	}
}

// An authenticated session is no longer pending and is not ended by the
// deadlines that bounded its handshake.
func TestManagementStreamSessionOutlivesHandshakeBounds(t *testing.T) {
	const bound = 500 * time.Millisecond
	serverConfigFor, clientConfigFor := managementTestConfigs(t)
	containers := &managementContainers{}
	handshakes := &managementHandshakes{limit: 1, idle: bound, timeout: bound}
	stop := managementOperator(t, serverConfigFor(interceptor.OrgModeStrict), clientConfigFor(managementTestOperator, "operator"), handshakes, "operator", containers, nil)

	// An answer proves the listener has finished the handshake.
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	waitForPendingHandshakes(t, handshakes)
	time.Sleep(bound + bound/2)
	if err := stop(); err != nil {
		t.Fatalf("session ended with its handshake bounds: %v", err)
	}
	if got := containers.stopped.Load(); got != 2 {
		t.Fatalf("stop called %d times", got)
	}
}
