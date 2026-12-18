package liteclient

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	"github.com/wendylabsinc/wendy/go/internal/shared/literelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshalpn"
	"github.com/wendylabsinc/wendy/go/internal/shared/seriallock"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	wendypb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.bug.st/serial"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// The WendyCom protocol version this client speaks, exchanged in the handshake.
// The major number must match the device's; minor is informational.
const (
	versionMajor = 2
	versionMinor = 1
)

// ErrNoHandshakeResponse marks a completed read budget with no WendyCom
// handshake response. A port open, write or other transport failure is distinct.
var ErrNoHandshakeResponse = errors.New("no WendyCom handshake response")

var ErrUnsupportedProtocol = errors.New("unsupported device protocol version")

type protocolVersion struct {
	Major uint32
	Minor uint32
}

type DeviceIdentity struct {
	ID          string
	Name        string
	DisplayName string
	// EnrolledDeviceID is the enrolled device UUID; empty when the board is
	// unenrolled or its firmware predates the field.
	EnrolledDeviceID string
	// TenantID is populated by USB discovery's optional enrollment status read.
	TenantID string
}

type DeviceInfo struct {
	OS              string
	OSVersion       string
	CPUArchitecture string
	// Target is the SoC name, e.g. "esp32c6".
	Target string
	// Board identifies the board, e.g. "esp32s3_seeed_xiao_native". Empty when
	// the device does not know which board it runs on.
	Board            string
	WasmAppSupport   bool
	NativeAppSupport bool
}

// BuildInfo tells how the Wendy Lite firmware of a device was built. A field
// is "" when the build does not know it, typically when wendy-lite was not
// configured with its tools/configure.py.
type BuildInfo struct {
	// OSVersion is the version of the wendy-lite source
	// (CONFIG_WENDY_VERSION): "X.Y.Z" for the tag vX.Y.Z, else the full
	// commit hash, with "-dirty" when the source had uncommitted changes.
	OSVersion string
	// BuildProfile is the configurator input values
	// (CONFIG_WENDY_BUILD_PROFILE), a JSON object on one line.
	BuildProfile string
	// BuildTool is "idf-" followed by the ESP-IDF version, e.g. "idf-v6.0.3".
	BuildTool string
}

// ErrBuildInfoUnsupported reports that the firmware of the device is older
// than the get_build_info command: it answers an unknown command with
// WENDY_COM_RESULT_UNKNOWN_ERROR.
var ErrBuildInfoUnsupported = errors.New("the device firmware does not support get_build_info")

// ErrSerialPortUnavailable marks failures that happened before a serial port
// was successfully opened. Callers that probe for Wendy Lite firmware use it
// to distinguish a busy/missing/inaccessible port from a port that opened but
// failed the WendyCom handshake.
var ErrSerialPortUnavailable = errors.New("serial port unavailable")

// ErrSelectedBoardChanged reports that the selected USB board was replaced
// while waiting or connecting. A retry would reach a different board, and a
// client that already opened it has been closed and cannot be reused.
var ErrSelectedBoardChanged = errors.New("selected USB board changed")

type AppType int

// ConfPushMode selects how a pushed configuration combines with the one
// stored on the device: replace it entirely, or update it keeping the root
// fields the pushed configuration does not provide.
type ConfPushMode int

const (
	ConfPushModeReplace ConfPushMode = iota
	ConfPushModeUpdate
)

// ConsoleChunk is one piece of console output streamed by the device.
type ConsoleChunk struct {
	Gap    bool // data was lost before this chunk
	Stderr bool
	Data   []byte
}

const (
	AppTypeWasm AppType = iota
	AppTypeNative

	// consoleLease is the attachment duration requested in rolling mode;
	// consoleRenew re-arms it well before it expires.
	consoleLease = 20 * time.Second
	consoleRenew = 10 * time.Second
)

// subscription is one waiter registered with the read loop. The read loop
// delivers every message matching filter to ch. The channel capacity is a
// throughput smoother, not a correctness mechanism: dispatch blocks on a full
// channel, so a subscriber must keep draining until unsubscribed.
type subscription struct {
	filter func(*wendypb.WendyComMessage) bool
	ch     chan *wendypb.WendyComMessage
}

// sensorDataListener boxes a listener so registrations have an identity:
// func values are not comparable, so the slice could not be pruned otherwise.
type sensorDataListener struct {
	fn func(*sensorlinkpb.SensorData)
}

// WendyLiteClient drives one connection to one device: connect once, then
// Close is terminal — create a new client to reconnect.
type WendyLiteClient struct {
	link                 wcomLink
	serialLock           *seriallock.Lock
	foregroundLease      *serialsession.Lease
	foreground           atomic.Pointer[foreground]
	requestIdGen         atomic.Uint32
	eventIdGen           atomic.Uint32
	peerProtocolVersion  protocolVersion
	peerUSBMeshSupported bool
	peerCert             *x509.Certificate // set by a verified connect; see PeerCertificate

	closeOnce sync.Once
	closeErr  error
	readDone  sync.WaitGroup // tracks the readLoop goroutine
	done      chan struct{}  // closed once the read loop exits; see Done

	mu      sync.Mutex // guards subs and readErr
	subs    []*subscription
	readErr error // set once the read loop dies; refuses new subscriptions

	// Sensor data is delivered straight from the read loop, so its listeners
	// must not wait on mu. The stored slice is never mutated once published:
	// dispatch loads and ranges over it lock-free, and registration swaps in
	// a fresh copy under listenerMu.
	listenerMu          sync.Mutex
	sensorDataListeners atomic.Pointer[[]*sensorDataListener]
}

func NewWendyLiteClient() *WendyLiteClient {
	return &WendyLiteClient{done: make(chan struct{})}
}

// Done returns a channel that is closed once the connection is gone: lost, or
// torn down by Close. It lets a caller that only listens — sensor data reaches
// their listeners with no end-of-stream marker — notice the device dropping
// off. It never closes on a client that never connected.
func (c *WendyLiteClient) Done() <-chan struct{} {
	return c.done
}

// PeerCertificate returns the device's leaf certificate, or nil when the
// connection did not verify it. Authenticated LAN, BLE, and Cloud relay
// connections set it; serial and unverified connections return nil.
func (c *WendyLiteClient) PeerCertificate() *x509.Certificate {
	return c.peerCert
}

func (c *WendyLiteClient) ConnectInsecure(address string) error {
	return c.ConnectInsecureContext(context.Background(), address)
}

// ConnectInsecureContext bounds both TLS and WendyCom handshakes.
func (c *WendyLiteClient) ConnectInsecureContext(ctx context.Context, address string) error {
	return c.ConnectInsecureContextWithTrace(ctx, address, nil)
}

// ConnectInsecureContextWithTrace reports the time spent in each connection phase.
func (c *WendyLiteClient) ConnectInsecureContextWithTrace(ctx context.Context, address string, trace func(phase string, elapsed time.Duration, err error)) error {
	config := &tls.Config{InsecureSkipVerify: true} //nolint:gosec -- unprovisioned devices use self-signed certificates
	var conn net.Conn
	var err error
	if trace == nil {
		dialer := tls.Dialer{Config: config}
		conn, err = dialer.DialContext(ctx, "tcp", address)
	} else {
		conn, err = dialTLSWithTrace(ctx, address, config, trace)
	}
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	stopCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopCancel()
	c.link = newDirectLink(conn)
	started := time.Now()
	err = c.handshake()
	if trace != nil {
		trace("wendycom", time.Since(started), err)
	}
	if err != nil {
		c.link.close()
		c.link = nil
		return fmt.Errorf("handshake: %w", err)
	}
	c.startReadLoop()
	return nil
}

// Use the caller's shared deadline and the same dial settings as tls.Dialer.
func dialTLSWithTrace(ctx context.Context, address string, config *tls.Config, trace func(string, time.Duration, error)) (net.Conn, error) {
	started := time.Now()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	trace("tcp", time.Since(started), err)
	if err != nil {
		return nil, err
	}
	config.ServerName, _, _ = net.SplitHostPort(address)
	conn := tls.Client(raw, config)
	started = time.Now()
	err = conn.HandshakeContext(ctx)
	trace("tls", time.Since(started), err)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

func (c *WendyLiteClient) ConnectWithMutualAuthentication(address string, cert tls.Certificate, rootCAs x509.CertPool) error {
	return c.ConnectWithMutualAuthenticationContext(context.Background(), address, cert, rootCAs)
}

// ConnectWithMutualAuthenticationContext bounds the TCP, TLS, and WendyCom
// handshakes by ctx.
func (c *WendyLiteClient) ConnectWithMutualAuthenticationContext(ctx context.Context, address string, cert tls.Certificate, rootCAs x509.CertPool) error {
	// Verify the certificate chain against our root CAs but skip hostname
	// checking — devices on a local network don't have SANs.
	tlsCfg := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			certs := make([]*x509.Certificate, len(rawCerts))
			for i, raw := range rawCerts {
				c, err := x509.ParseCertificate(raw)
				if err != nil {
					return fmt.Errorf("parsing server certificate: %w", err)
				}
				certs[i] = c
			}
			opts := x509.VerifyOptions{
				Roots:         &rootCAs,
				Intermediates: x509.NewCertPool(),
			}
			for _, c := range certs[1:] {
				opts.Intermediates.AddCert(c)
			}
			if _, err := certs[0].Verify(opts); err != nil {
				return fmt.Errorf("server certificate verification failed: %w", err)
			}
			return nil
		},
	}
	return c.connectTLSContext(ctx, address, tlsCfg)
}

func (c *WendyLiteClient) ConnectToSerial(device string) error {
	return c.ConnectToSerialContext(context.Background(), device)
}

// ConnectToSerialContext allows cancellation of the serial WendyCom handshake.
func (c *WendyLiteClient) ConnectToSerialContext(ctx context.Context, device string) error {
	return c.connectSerialSession(ctx, device, false)
}

func (c *WendyLiteClient) ConnectToSerialProbe(ctx context.Context, device string) error {
	return c.connectSerialSession(ctx, device, true)
}

func wendySerialMode() *serial.Mode {
	mode := &serial.Mode{BaudRate: 115200, DataBits: 8, Parity: serial.NoParity, StopBits: serial.OneStopBit}
	if runtime.GOOS == "windows" {
		// The Windows driver asserts both lines by default. Opening an ESP32
		// native USB serial port that way can reset the chip.
		mode.InitialStatusBits = &serial.ModemOutputBits{}
	}
	return mode
}

func (c *WendyLiteClient) connectSerialSession(ctx context.Context, device string, probe bool) error {
	return c.connectPhysicalSession(ctx, device, probe, func() error {
		return c.connectToSerial(ctx, device, func(device string) (io.ReadWriteCloser, error) {
			return serial.Open(device, wendySerialMode())
		})
	})
}

func (c *WendyLiteClient) connectToSerial(ctx context.Context, device string, open func(string) (io.ReadWriteCloser, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, err := seriallock.Acquire(device)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSerialPortUnavailable, err)
	}
	port, err := open(device)
	if err != nil {
		lock.Release()
		return fmt.Errorf("%w: open serial: %w", ErrSerialPortUnavailable, err)
	}
	link := newSerialLinkConn(port)
	c.link = link
	c.serialLock = lock
	if err := c.handshakeSerialContext(ctx, link); err != nil {
		link.close() // also stops the keep-alive loop linkHandshake may have started
		lock.Release()
		c.link = nil
		c.serialLock = nil
		return fmt.Errorf("handshake: %w", err)
	}
	c.startReadLoop()
	return nil
}

func (c *WendyLiteClient) handshakeSerialContext(ctx context.Context, link *directLink) error {
	stopCancel := context.AfterFunc(ctx, func() { link.close() })
	err := c.handshake()
	if !stopCancel() {
		// close is idempotent and joins the cancellation callback's teardown.
		// Never return a live client while cancellation still closes its port.
		link.close()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// ConnectViaRelay authenticates directly to the device over an opaque broker
// stream. The supplied Cloud connection and metadata retain their normal auth.
// cert carries the operator's presentation chain; deviceTrustChain verifies
// the device, whose issuing authority can differ from the operator's.
// This method owns cc on every path, including invalid local credentials.
func (c *WendyLiteClient) ConnectViaRelay(ctx context.Context, cc *grpc.ClientConn, assetID string,
	cert tls.Certificate, deviceTrustChain, deviceID string, options RelayOptions) error {
	cfg, err := deviceTLSConfig(ctx, cert, deviceTrustChain, deviceID, options.DeviceTrustFallback, nil)
	if err != nil {
		cc.Close()
		return err
	}
	raw, err := openRelayConn(ctx, cc, assetID, options)
	if err != nil {
		return err
	}
	// The opaque relay can cross a BLE mesh uplink. Bound setup without
	// assuming a direct Internet path; the caller can still cancel sooner.
	handshakeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(handshakeCtx); err != nil {
		raw.Close()
		return fmt.Errorf("device mTLS over relay: %w", err)
	}
	deadline, _ := handshakeCtx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		raw.Close()
		return err
	}
	if _, err := conn.Write(raw.Grant()); err != nil {
		raw.Close()
		return fmt.Errorf("forward Lite grant: %w", err)
	}
	var ack [4]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		raw.Close()
		return fmt.Errorf("device refused Lite session grant: %w", err)
	}
	if string(ack[:]) != "WLA2" {
		raw.Close()
		return fmt.Errorf("device refused Lite session grant")
	}
	if err := raw.Established(); err != nil {
		raw.Close()
		return err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		raw.Close()
		return err
	}
	// Close the raw pipe first so TLS shutdown cannot block behind a stalled
	// broker write. No application message is sent until mTLS succeeds.
	c.link = newDirectLink(&relayTLSConn{Conn: conn, raw: raw})
	if err := c.handshakeWithin(60 * time.Second); err != nil {
		c.link.close()
		c.link = nil
		return fmt.Errorf("handshake: %w", err)
	}
	c.peerCert = conn.ConnectionState().PeerCertificates[0]
	c.startReadLoop()
	return nil
}

type relayTLSConn struct {
	*tls.Conn
	raw *relayConn
}

func (c *relayTLSConn) Close() error { return c.raw.Close() }

func (c *WendyLiteClient) Close() error {
	if c.link == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closeErr = c.link.close()
		c.readDone.Wait()
		c.serialLock.Release()
		if c.foregroundLease != nil {
			c.foregroundLease.Close()
		}
	})
	return c.closeErr
}

func (c *WendyLiteClient) Ping() error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_Ping{
			Ping: &wendypb.WendyComPingParams{},
		},
	}, 0)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

// ErrBadState is the result of a command the device refused in its present
// state, which is also how firmware answers a command it does not allow the
// connected peer.
var ErrBadState = errors.New("bad state")

// ClockPing is one answered ping command, for relating the device's clock to
// this end's.
type ClockPing struct {
	// Sent is read just before the command was sent and Received once its
	// answer was had, on this end's clock.
	Sent, Received time.Time
	// Reply holds rx_us and tx_us, the device's clock when the command arrived
	// and when its answer left: the clock its SensorData.ts_us is on. It is
	// nil from firmware that answers a ping without them.
	Reply *sensorlinkpb.Ping
}

// ClockPing sends the ping command and waits for its answer, until ctx is done
// or timeout has passed (<= 0 for no timeout). A device that refuses the
// command answers with a result, which is the error: ErrBadState from firmware
// that does not let a device peer ping.
func (c *WendyLiteClient) ClockPing(ctx context.Context, timeout time.Duration) (ClockPing, error) {
	ping := ClockPing{Sent: time.Now()}
	resp, err := c.sendCommandContext(ctx, &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params:    &wendypb.WendyComCommand_Ping{Ping: &wendypb.WendyComPingParams{}},
	}, timeout)
	ping.Received = time.Now()
	if err != nil {
		return ClockPing{}, err
	}
	if err := resultToError(resp.Result); err != nil {
		return ClockPing{}, fmt.Errorf("device returned error: %w", err)
	}
	ping.Reply = resp.GetPing()
	return ping, nil
}

// ResetTargetDevice reboots the device. appAutoStart=false keeps the app
// stopped after the reboot; delay postpones the auto-start (an AppStart
// command cuts the delay short). Both settings apply to the next boot only.
func (c *WendyLiteClient) ResetTargetDevice(appAutoStart bool, delay time.Duration) error {
	if delay < 0 || delay/time.Millisecond > math.MaxUint32 {
		return fmt.Errorf("delay %v out of range", delay)
	}
	// The device reboots on receipt, so no ack is expected.
	return c.link.send(&wendypb.WendyComMessage{
		Msg: &wendypb.WendyComMessage_Command{Command: &wendypb.WendyComCommand{
			RequestId: c.requestIdGen.Add(1),
			Params: &wendypb.WendyComCommand_Reboot{
				Reboot: &wendypb.WendyComRebootParams{
					AppAutoStart:      proto.Bool(appAutoStart),
					AppAutoStartDelay: uint32(delay / time.Millisecond),
				},
			},
		}},
	})
}

// rebootDrainTimeout bounds WaitReboot when a serial peer keeps the port
// open while it restarts, as a USB-to-UART bridge does.
const rebootDrainTimeout = 5 * time.Second

// WaitReboot follows ResetTargetDevice before Close. Serial Close sends the
// leave-protocol escape, and sending it right after REBOOT can discard that
// command before the device handles it. On a serial link, WaitReboot returns
// once the peer drops the link, after rebootDrainTimeout, or when ctx ends.
// Other transports send no escape, so it returns at once.
func (c *WendyLiteClient) WaitReboot(ctx context.Context) {
	_, local := c.link.(*localManagementLink)
	if link, ok := c.link.(*directLink); !local && (!ok || !link.isSerial) {
		return
	}
	timer := time.NewTimer(rebootDrainTimeout)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (c *WendyLiteClient) PushApp(path string, appType AppType, onProgress func(written, total uint32)) error {
	var pbAppType wendypb.WendyComAppType
	switch appType {
	case AppTypeWasm:
		pbAppType = wendypb.WendyComAppType_WENDY_COM_APP_TYPE_WASM
	case AppTypeNative:
		pbAppType = wendypb.WendyComAppType_WENDY_COM_APP_TYPE_NATIVE
	default:
		return fmt.Errorf("unknown app type %d", appType)
	}
	return c.pushFile(context.Background(), path, onProgress, uploadCommands{
		begin: func(size uint32) *wendypb.WendyComCommand {
			return &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_AppPushBegin{
				AppPushBegin: &wendypb.WendyComAppPushBeginParams{Size: size, AppType: pbAppType},
			}}
		},
		write: func(offset uint32, data []byte) *wendypb.WendyComCommand {
			return &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_AppPushData{
				AppPushData: &wendypb.WendyComAppPushDataParams{Offset: offset, Data: data},
			}}
		},
		end: &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_AppPushEnd{
			AppPushEnd: &wendypb.WendyComAppPushEndParams{},
		}},
	})
}

// PushHostedCompanion streams a radio OTA image through the P4's physical link.
func (c *WendyLiteClient) PushHostedCompanion(ctx context.Context, path string, onProgress func(written, total uint32)) error {
	return c.pushFile(ctx, path, onProgress, uploadCommands{
		begin: func(size uint32) *wendypb.WendyComCommand {
			return &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_HostedCompanionOtaBegin{
				HostedCompanionOtaBegin: &wendypb.WendyComHostedCompanionOtaBeginParams{Size: size},
			}}
		},
		write: func(offset uint32, data []byte) *wendypb.WendyComCommand {
			return &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_HostedCompanionOtaWrite{
				HostedCompanionOtaWrite: &wendypb.WendyComHostedCompanionOtaWriteParams{Offset: offset, Data: data},
			}}
		},
		end: &wendypb.WendyComCommand{Params: &wendypb.WendyComCommand_HostedCompanionOtaEnd{
			HostedCompanionOtaEnd: &wendypb.WendyComHostedCompanionOtaEndParams{},
		}},
		// A missing USB reply must not consume the entire OTA budget.
		timeout: 15 * time.Second,
	})
}

type uploadCommands struct {
	begin   func(size uint32) *wendypb.WendyComCommand
	write   func(offset uint32, data []byte) *wendypb.WendyComCommand
	end     *wendypb.WendyComCommand
	timeout time.Duration
}

func (c *WendyLiteClient) pushFile(ctx context.Context, path string, onProgress func(written, total uint32), commands uploadCommands) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat: %w", err)
	}
	if info.Size() > math.MaxUint32 {
		return fmt.Errorf("upload file too large: %d bytes exceeds 4 GiB limit", info.Size())
	}
	size := uint32(info.Size())

	send := func(cmd *wendypb.WendyComCommand) error {
		cmd.RequestId = c.requestIdGen.Add(1)
		resp, err := c.sendCommandContext(ctx, cmd, commands.timeout)
		if err != nil {
			return err
		}
		if err := resultToError(resp.Result); err != nil {
			return fmt.Errorf("device returned error: %w", err)
		}
		return nil
	}
	if err := send(commands.begin(size)); err != nil {
		return fmt.Errorf("push begin: %w", err)
	}

	buf := make([]byte, c.link.preferredChunkSize())
	var offset uint32
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if err := send(commands.write(offset, buf[:n])); err != nil {
				return fmt.Errorf("push data at offset %d: %w", offset, err)
			}
			offset += uint32(n)
			if onProgress != nil {
				onProgress(offset, size)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
	}

	if err := send(commands.end); err != nil {
		return fmt.Errorf("push end: %w", err)
	}
	return nil
}

var ErrHostedCompanionUnavailable = errors.New("ESP-Hosted companion unavailable")

func (c *WendyLiteClient) HostedCompanionBuildID(ctx context.Context) (string, error) {
	resp, err := c.sendCommandContext(ctx, &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_GetHostedCompanion{
			GetHostedCompanion: &wendypb.WendyComGetHostedCompanionParams{},
		},
	}, 0)
	if err != nil {
		return "", err
	}
	if resp.Result == wendypb.WendyComResult_WENDY_COM_RESULT_BAD_STATE {
		return "", ErrHostedCompanionUnavailable
	}
	if err := resultToError(resp.Result); err != nil {
		return "", err
	}
	info := resp.GetHostedCompanion()
	if info == nil {
		return "", fmt.Errorf("missing ESP-Hosted companion information")
	}
	return info.BuildId, nil
}

// PushConf writes a configuration to the device's wendy_conf partition. The
// new configuration takes effect after reboot.
func (c *WendyLiteClient) PushConf(conf *wendypb.WendyConf, mode ConfPushMode, onProgress func(written, total uint32)) error {
	var pbMode wendypb.WendyComConfPushMode
	switch mode {
	case ConfPushModeReplace:
		pbMode = wendypb.WendyComConfPushMode_WENDY_COM_CONF_PUSH_MODE_REPLACE
	case ConfPushModeUpdate:
		pbMode = wendypb.WendyComConfPushMode_WENDY_COM_CONF_PUSH_MODE_UPDATE
	default:
		return fmt.Errorf("unknown conf push mode %d", mode)
	}

	blob, err := proto.Marshal(conf)
	if err != nil {
		return fmt.Errorf("marshal conf: %w", err)
	}
	if len(blob) > math.MaxUint32 {
		return fmt.Errorf("conf too large: %d bytes exceeds 4 GiB limit", len(blob))
	}
	size := uint32(len(blob))

	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_ConfPushBegin{
			ConfPushBegin: &wendypb.WendyComConfPushBeginParams{Size: size, Mode: pbMode},
		},
	}, 0)
	if err != nil {
		return fmt.Errorf("push begin: %w", err)
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("push begin: device returned error: %w", err)
	}

	chunk := c.link.preferredChunkSize()
	for offset := uint32(0); offset < size; {
		n := min(size-offset, uint32(chunk))
		resp, err := c.sendCommand(&wendypb.WendyComCommand{
			RequestId: c.requestIdGen.Add(1),
			Params: &wendypb.WendyComCommand_ConfPushData{
				ConfPushData: &wendypb.WendyComConfPushDataParams{
					Offset: offset,
					Data:   blob[offset : offset+n],
				},
			},
		}, 0)
		if err != nil {
			return fmt.Errorf("push data at offset %d: %w", offset, err)
		}
		if err := resultToError(resp.Result); err != nil {
			return fmt.Errorf("push data at offset %d: device returned error: %w", offset, err)
		}
		offset += n
		if onProgress != nil {
			onProgress(offset, size)
		}
	}

	resp, err = c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_ConfPushEnd{
			ConfPushEnd: &wendypb.WendyComConfPushEndParams{},
		},
	}, 0)
	if err != nil {
		return fmt.Errorf("push end: %w", err)
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("push end: device returned error: %w", err)
	}
	return nil
}

func (c *WendyLiteClient) StopApp() error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_AppStop{
			AppStop: &wendypb.WendyComAppStopParams{},
		},
	}, 0)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

func (c *WendyLiteClient) StartApp() error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_AppStart{
			AppStart: &wendypb.WendyComAppStartParams{},
		},
	}, 0)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

func (c *WendyLiteClient) GetDeviceIdentity(timeout time.Duration) (*DeviceIdentity, error) {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_GetDeviceIdentity{
			GetDeviceIdentity: &wendypb.WendyComGetDeviceIdentityParams{},
		},
	}, timeout)
	if err != nil {
		return nil, err
	}
	if err := resultToError(resp.Result); err != nil {
		return nil, fmt.Errorf("device returned error: %w", err)
	}
	di := resp.GetDeviceIdentity()
	if di == nil {
		return nil, fmt.Errorf("device returned no identity")
	}
	return &DeviceIdentity{
		ID:               di.GetId(),
		Name:             di.GetName(),
		DisplayName:      di.GetDisplayName(),
		EnrolledDeviceID: di.GetEnrolledDeviceId(),
	}, nil
}

func (c *WendyLiteClient) GetDeviceInfo(timeout time.Duration) (*DeviceInfo, error) {
	return c.GetDeviceInfoContext(context.Background(), timeout)
}

// GetDeviceInfoContext allows cancellation while waiting for the device info response.
func (c *WendyLiteClient) GetDeviceInfoContext(ctx context.Context, timeout time.Duration) (*DeviceInfo, error) {
	resp, err := c.sendCommandContext(ctx, &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_GetDeviceInfo{
			GetDeviceInfo: &wendypb.WendyComGetDeviceInfoParams{},
		},
	}, timeout)
	if err != nil {
		return nil, err
	}
	if err := resultToError(resp.Result); err != nil {
		return nil, fmt.Errorf("device returned error: %w", err)
	}
	di := resp.GetDeviceInfo()
	if di == nil {
		return nil, fmt.Errorf("device returned no info")
	}
	return &DeviceInfo{
		OS:               di.GetOs(),
		OSVersion:        di.GetOsVersion(),
		CPUArchitecture:  di.GetCpuArchitecture(),
		Target:           di.GetTarget(),
		Board:            di.GetBoard(),
		WasmAppSupport:   di.GetWasmAppSupport(),
		NativeAppSupport: di.GetNativeAppSupport(),
	}, nil
}

// GetBuildInfo asks the device how its firmware was built. The values are
// returned as the device gives them. A firmware older than the command gives
// ErrBuildInfoUnsupported.
func (c *WendyLiteClient) GetBuildInfo(timeout time.Duration) (*BuildInfo, error) {
	return c.GetBuildInfoContext(context.Background(), timeout)
}

// GetBuildInfoContext allows cancellation while waiting for the build info response.
func (c *WendyLiteClient) GetBuildInfoContext(ctx context.Context, timeout time.Duration) (*BuildInfo, error) {
	resp, err := c.sendCommandContext(ctx, &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_GetBuildInfo{
			GetBuildInfo: &wendypb.WendyComGetBuildInfoParams{},
		},
	}, timeout)
	if err != nil {
		return nil, err
	}
	if resp.Result == wendypb.WendyComResult_WENDY_COM_RESULT_UNKNOWN_ERROR {
		return nil, ErrBuildInfoUnsupported
	}
	if err := resultToError(resp.Result); err != nil {
		return nil, fmt.Errorf("device returned error: %w", err)
	}
	bi := resp.GetBuildInfo()
	if bi == nil {
		return nil, fmt.Errorf("device returned no build info")
	}
	return &BuildInfo{
		OSVersion:    bi.GetOsVersion(),
		BuildProfile: bi.GetBuildProfile(),
		BuildTool:    bi.GetBuildTool(),
	}, nil
}

// GetSensorManifest asks the device for its sensor-link manifest. The
// returned type is the generated wendypb type directly, not a mirrored
// client-package struct: sensor-link is a wire contract shared across
// modules beyond this console, so there's no reason to hide it behind a
// second type.
func (c *WendyLiteClient) GetSensorManifest(timeout time.Duration) (*sensorlinkpb.SensorManifest, error) {
	return c.GetSensorManifestContext(context.Background(), timeout)
}

// GetSensorManifestContext allows cancellation while waiting for the SensorLink manifest response.
func (c *WendyLiteClient) GetSensorManifestContext(ctx context.Context, timeout time.Duration) (*sensorlinkpb.SensorManifest, error) {
	resp, err := c.sendCommandContext(ctx, &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_SensorLinkGetManifest{
			SensorLinkGetManifest: &sensorlinkpb.GetSensorManifest{},
		},
	}, timeout)
	if err != nil {
		return nil, err
	}
	if err := resultToError(resp.Result); err != nil {
		return nil, fmt.Errorf("device returned error: %w", err)
	}
	m := resp.GetSensorLinkManifest()
	if m == nil {
		return nil, fmt.Errorf("device returned no manifest")
	}
	return m, nil
}

// SensorLinkSubscribe asks the device to start streaming SensorData for
// the given channel IDs.
func (c *WendyLiteClient) SensorLinkSubscribe(channelIDs []uint32, timeout time.Duration) error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_SensorLinkSubscribe{
			SensorLinkSubscribe: &sensorlinkpb.Subscribe{ChannelId: channelIDs},
		},
	}, timeout)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

// SensorLinkUnsubscribe asks the device to stop streaming SensorData for
// the given channel IDs.
func (c *WendyLiteClient) SensorLinkUnsubscribe(channelIDs []uint32, timeout time.Duration) error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_SensorLinkUnsubscribe{
			SensorLinkUnsubscribe: &sensorlinkpb.Unsubscribe{ChannelId: channelIDs},
		},
	}, timeout)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

// ConsoleAttach asks the device to stream its console output and returns the
// chunk channel plus an idempotent detach function. The channel is closed on
// detach and on connection loss. detach stops local delivery, then tells the
// device to stop streaming and returns its result. With abrupt the detach
// command is only sent, without waiting for the device's acknowledgment —
// for teardown paths where waiting could hang (device unresponsive, network
// loss) and the caller closes the connection right after.
//
// With rollingMode the attachment is a lease: it is requested for
// consoleLease and silently renewed every consoleRenew, so the device
// detaches by itself within consoleLease if this client dies without
// detaching. Without rollingMode the device stays attached until detach.
//
// With blockingMode the device captures losslessly: writers on the device
// block when the capture buffer is full, until it is drained. Without
// blockingMode the oldest buffered data is dropped instead and the loss is
// reported as a gap.
func (c *WendyLiteClient) ConsoleAttach(rollingMode bool, blockingMode bool) (<-chan ConsoleChunk, func(abrupt bool) error, error) {
	eventID := c.eventIdGen.Add(1)

	// Subscribe before attaching so no chunk is lost.
	sub, err := c.subscribe(func(m *wendypb.WendyComMessage) bool {
		e := m.GetEvent()
		if e == nil || e.GetEventId() != eventID || e.GetConsoleData() == nil {
			return false
		}
		// STDIN is inbound-only; future output selectors must not be relabeled as stdout.
		io := e.GetConsoleData().GetIo()
		return io == wendypb.WendyComConsoleIo_WENDY_COM_CONSOLE_IO_STANDARD_OUTPUT ||
			io == wendypb.WendyComConsoleIo_WENDY_COM_CONSOLE_IO_STANDARD_ERROR
	}, 16)
	if err != nil {
		return nil, nil, err
	}

	var lease time.Duration
	if rollingMode {
		lease = consoleLease
	}
	if err := c.sendConsoleAttach(eventID, lease, blockingMode); err != nil {
		c.unsubscribe(sub)
		return nil, nil, err
	}

	out := make(chan ConsoleChunk)
	done := make(chan struct{})  // closed by detach
	ended := make(chan struct{}) // closed once sub.ch is closed (detach or connection loss)
	go func() {
		for msg := range sub.ch {
			cd := msg.GetEvent().GetConsoleData()
			chunk := ConsoleChunk{
				Gap:    cd.GetGap(),
				Stderr: cd.GetIo() == wendypb.WendyComConsoleIo_WENDY_COM_CONSOLE_IO_STANDARD_ERROR,
				Data:   cd.GetData(),
			}
			// Keep draining sub.ch after detach: a dispatch blocked on a full
			// sub.ch holds the client mutex, and detach's unsubscribe needs
			// that mutex — discarding here breaks the cycle.
			select {
			case out <- chunk:
			case <-done:
			}
		}
		close(ended)
		close(out)
	}()

	var renewer sync.WaitGroup
	if rollingMode {
		renewer.Add(1)
		go func() {
			defer renewer.Done()
			ticker := time.NewTicker(consoleRenew)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					// A failed renewal is not fatal: the next tick retries,
					// and a lost connection ends the loop via ended.
					_ = c.sendConsoleAttach(eventID, consoleLease, blockingMode)
				case <-ended:
					return
				}
			}
		}()
	}

	var once sync.Once
	var detachErr error
	detach := func(abrupt bool) error {
		once.Do(func() {
			close(done)
			c.unsubscribe(sub)
			renewer.Wait() // no renewal may land after the detach command
			detachErr = c.sendConsoleDetach(context.Background(), eventID, abrupt)
		})
		return detachErr
	}
	return out, detach, nil
}

func (c *WendyLiteClient) sendConsoleAttach(eventID uint32, duration time.Duration, blocking bool) error {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_ConsoleAttach{
			ConsoleAttach: &wendypb.WendyComConsoleAttachParams{
				EventId:  eventID,
				Duration: uint32(duration / time.Millisecond),
				Blocking: blocking,
			},
		},
	}, 0)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

func (c *WendyLiteClient) sendConsoleDetach(ctx context.Context, eventID uint32, abrupt bool) error {
	cmd := &wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_ConsoleDetach{
			ConsoleDetach: &wendypb.WendyComConsoleDetachParams{EventId: eventID},
		},
	}
	if abrupt {
		return c.link.send(&wendypb.WendyComMessage{
			Msg: &wendypb.WendyComMessage_Command{Command: cmd},
		})
	}
	resp, err := c.sendCommandContext(ctx, cmd, 0)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("device returned error: %w", err)
	}
	return nil
}

// ConsolePushStdinData injects data into the device's stdin. Fire-and-forget:
// the device sends no acknowledgment.
func (c *WendyLiteClient) ConsolePushStdinData(data []byte) error {
	for len(data) > 0 {
		n := min(len(data), c.link.preferredChunkSize())
		err := c.link.send(&wendypb.WendyComMessage{
			Msg: &wendypb.WendyComMessage_Event{
				Event: &wendypb.WendyComEvent{
					Data: &wendypb.WendyComEvent_ConsoleData{
						ConsoleData: &wendypb.WendyComConsoleData{
							Io:   wendypb.WendyComConsoleIo_WENDY_COM_CONSOLE_IO_STANDARD_INPUT,
							Gap:  false,
							Data: data[:n],
						},
					},
				},
			},
		})
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func resultToError(result wendypb.WendyComResult) error {
	switch result {
	case wendypb.WendyComResult_WENDY_COM_RESULT_OK:
		return nil
	case wendypb.WendyComResult_WENDY_COM_RESULT_BAD_PROTOCOL_VERSION:
		return errors.New("bad protocol version")
	case wendypb.WendyComResult_WENDY_COM_RESULT_BAD_STATE:
		return ErrBadState
	case wendypb.WendyComResult_WENDY_COM_RESULT_BUSY:
		return errors.New("device busy")
	case wendypb.WendyComResult_WENDY_COM_RESULT_BAD_APP_TYPE:
		return errors.New("bad app type")
	case wendypb.WendyComResult_WENDY_COM_RESULT_BAD_APP_SIZE:
		return errors.New("bad app size")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_NO_WIFI:
		return errors.New("WiFi is not supported by this device")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_NO_BLE:
		return errors.New("BLE is not supported by this device")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_NO_ESPNOW:
		return errors.New("ESP-NOW is not supported by this device")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_NO_NAN:
		return errors.New("NAN is not supported by this device")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_BLE_PROFILE_UNSUPPORTED:
		return fmt.Errorf("the requested BLE radio profile is not supported by this device")
	case wendypb.WendyComResult_WENDY_COM_RESULT_NET_ONE_CARRIER_ONLY:
		return errors.New("only one carrier is supported at a time")
	case wendypb.WendyComResult_WENDY_COM_RESULT_BAD_CONF_SIZE:
		return errors.New("bad conf size")
	default: // includes WENDY_COM_RESULT_UNKNOWN_ERROR
		return fmt.Errorf("error %d", int32(result))
	}
}

// roundTrip sends a message and synchronously reads the peer's reply message.
// Only valid before readLoop is started (i.e. during the handshake); once the
// read loop owns the connection, use sendCommand/subscribe instead.
func (c *WendyLiteClient) roundTrip(req *wendypb.WendyComMessage, timeout time.Duration) (*wendypb.WendyComMessage, error) {
	if err := c.link.send(req); err != nil {
		return nil, err
	}
	return c.link.recv(timeout)
}

// subscribe registers a waiter with the read loop. Messages matching filter
// are delivered to the returned subscription's channel until unsubscribe.
// Subscribers are notified in reverse order of subscription: the most recent
// subscriber receives messages first.
func (c *WendyLiteClient) subscribe(filter func(*wendypb.WendyComMessage) bool, capacity int) (*subscription, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return nil, fmt.Errorf("connection lost: %w", c.readErr)
	}
	s := &subscription{filter: filter, ch: make(chan *wendypb.WendyComMessage, capacity)}
	c.subs = append(c.subs, s)
	return s, nil
}

// unsubscribe removes the subscriber and closes its channel. If failAll has
// already torn the subscription down (connection lost), the channel is already
// closed and must not be closed again — hence the channel is only closed here
// if the subscriber was actually removed.
func (c *WendyLiteClient) unsubscribe(s *subscription) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.subs)
	c.subs = slices.DeleteFunc(c.subs, func(x *subscription) bool { return x == s })
	if len(c.subs) < n {
		close(s.ch)
	}
}

// AddSensorDataListener registers fn for every SensorData the device sends —
// one chunk of a frame, which the caller reassembles — and returns a function
// that unregisters it, idempotently and safely after the connection has died.
//
// fn is called on the client's read loop — one chunk at a time, in arrival
// order, with no goroutine hop and no lock held. It therefore sits on the
// critical path of the whole connection: it must not block, and it must not
// call anything that waits for a device reply, since the read loop is busy
// running fn instead of reading that reply. The chunk and its payload belong
// to fn and stay valid after it returns.
func (c *WendyLiteClient) AddSensorDataListener(fn func(*sensorlinkpb.SensorData)) func() {
	l := &sensorDataListener{fn: fn}

	c.listenerMu.Lock()
	defer c.listenerMu.Unlock()
	next := append(c.loadSensorDataListeners(), l)
	c.sensorDataListeners.Store(&next)

	return func() {
		c.listenerMu.Lock()
		defer c.listenerMu.Unlock()
		next := slices.DeleteFunc(c.loadSensorDataListeners(),
			func(x *sensorDataListener) bool { return x == l })
		c.sensorDataListeners.Store(&next)
	}
}

// loadSensorDataListeners returns a copy the caller may append to or prune:
// the published slice is shared with a dispatch that holds no lock, so it can
// never be modified in place. Callers hold listenerMu.
func (c *WendyLiteClient) loadSensorDataListeners() []*sensorDataListener {
	if listeners := c.sensorDataListeners.Load(); listeners != nil {
		return slices.Clone(*listeners)
	}
	return nil
}

// startReadLoop hands c.link to the read loop goroutine and registers it with
// readDone so Close can wait for it to exit.
func (c *WendyLiteClient) startReadLoop() {
	c.readDone.Add(1)
	go c.readLoop(c.link)
}

// readLoop receives every message from the device and hands it to the first
// subscriber whose filter matches. It runs from the end of the handshake
// until the connection dies. The link is a parameter rather than read from
// c.link so the loop cannot race with Close mutating the client.
func (c *WendyLiteClient) readLoop(link wcomLink) {
	defer c.readDone.Done()
	for {
		msg, err := link.recv(0)
		if err != nil {
			c.failAll(err)
			close(c.done) // after failAll, so readErr is set when Done fires
			return
		}
		c.dispatch(msg)
	}
}

func (c *WendyLiteClient) dispatch(msg *wendypb.WendyComMessage) {
	if f := c.foreground.Load(); f != nil && f.deliver(msg) {
		return
	}
	// Sensor data arrives at video rates and goes to its listeners right
	// here, on this goroutine: the subscription path below would put a mutex
	// and a blocking channel send in front of every chunk. Handling it before
	// the lock also keeps it away from the log line at the bottom, which
	// would print a whole payload per chunk.
	if data := msg.GetSensorData(); data != nil {
		if listeners := c.sensorDataListeners.Load(); listeners != nil {
			for _, l := range *listeners {
				l.fn(data)
			}
		}
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.subs) - 1; i >= 0; i-- {
		if s := c.subs[i]; s.filter(msg) {
			s.ch <- msg
			return
		}
	}
	// Events may legitimately trail their subscription (e.g. console chunks
	// after detach); logging them would dump raw payloads to stderr.
	if msg.GetEvent() != nil {
		return
	}
	log.Printf("wendycom: unhandled message from device: %v", msg)
}

// failAll marks the connection dead and wakes every pending subscriber by
// closing its channel.
func (c *WendyLiteClient) failAll(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readErr = err
	for _, s := range c.subs {
		close(s.ch)
	}
	c.subs = nil
}

// sendCommand subscribes for the matching response, sends the command, and
// waits for the response or the timeout. A timeout <= 0 means no deadline.
func (c *WendyLiteClient) sendCommand(cmd *wendypb.WendyComCommand, timeout time.Duration) (*wendypb.WendyComResponse, error) {
	return c.sendCommandContext(context.Background(), cmd, timeout)
}

func (c *WendyLiteClient) sendCommandContext(ctx context.Context, cmd *wendypb.WendyComCommand, timeout time.Duration) (*wendypb.WendyComResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Subscribe before sending so a fast reply can't slip past us.
	sub, err := c.subscribe(func(m *wendypb.WendyComMessage) bool {
		r := m.GetResponse()
		return r != nil && r.RequestId == cmd.RequestId
	}, 1)
	if err != nil {
		return nil, err
	}
	defer c.unsubscribe(sub)

	if err := c.link.send(&wendypb.WendyComMessage{
		Msg: &wendypb.WendyComMessage_Command{Command: cmd},
	}); err != nil {
		return nil, err
	}

	var timer <-chan time.Time
	if timeout > 0 {
		timer = time.After(timeout)
	}
	select {
	case msg, ok := <-sub.ch:
		if !ok {
			return nil, fmt.Errorf("connection lost: %w", c.readErr)
		}
		return msg.GetResponse(), nil
	case <-timer:
		return nil, fmt.Errorf("timeout waiting for response to request %d", cmd.RequestId)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *WendyLiteClient) handshake() error {
	return c.handshakeWithin(3 * time.Second)
}

func (c *WendyLiteClient) handshakeWithin(budget time.Duration) error {
	if budget <= 0 {
		return context.DeadlineExceeded
	}
	if err := c.link.linkHandshake(); err != nil {
		return err
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Errorf("handshake id: %w", err)
	}
	id := binary.BigEndian.Uint32(b[:])
	reply, err := c.roundTrip(&wendypb.WendyComMessage{
		Msg: &wendypb.WendyComMessage_Handshake{
			Handshake: &wendypb.WendyComHandshake{
				HandshakeId: id,
				Version: &wendypb.WendyComProtocolVersion{
					Major: versionMajor,
					Minor: versionMinor,
				},
			},
		},
	}, budget)
	if err != nil {
		if errors.Is(err, errFrameReadTimeout) {
			return fmt.Errorf("%w: WendyCom protocol exchange: %w", ErrNoHandshakeResponse, err)
		}
		return fmt.Errorf("WendyCom protocol exchange: %w", err)
	}
	hs := reply.GetHandshake()
	switch {
	case hs == nil:
		return fmt.Errorf("unexpected reply message type")
	case hs.GetHandshakeId() != id:
		return fmt.Errorf("handshake ID mismatch")
	case hs.GetVersion() == nil:
		return fmt.Errorf("handshake missing version")
	case hs.GetVersion().GetMajor() != versionMajor:
		return fmt.Errorf("%w %d.%d", ErrUnsupportedProtocol,
			hs.GetVersion().GetMajor(), hs.GetVersion().GetMinor())
	}
	ver := hs.GetVersion()
	c.peerProtocolVersion = protocolVersion{Major: ver.GetMajor(), Minor: ver.GetMinor()}
	c.peerUSBMeshSupported = hs.GetUsbMeshSupported()
	return nil
}

// EnrollmentChallenge requests enrollment state over the active connection.
// Firmware controls which transports support bootstrap challenges.
// statusOnly observes completion without replacing the bootstrap nonce.
func (c *WendyLiteClient) EnrollmentChallenge(statusOnly bool) (*wendypb.WendyComEnrollmentChallenge, error) {
	return c.enrollmentChallenge(statusOnly, 5*time.Second)
}

// EnrollmentStatus reads enrollment without rotating the bootstrap nonce.
// Discovery uses a short timeout so older firmware remains discoverable.
func (c *WendyLiteClient) EnrollmentStatus(timeout time.Duration) (*wendypb.WendyComEnrollmentChallenge, error) {
	return c.enrollmentChallenge(true, timeout)
}

func (c *WendyLiteClient) enrollmentChallenge(statusOnly bool, timeout time.Duration) (*wendypb.WendyComEnrollmentChallenge, error) {
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_EnrollmentChallenge{
			EnrollmentChallenge: &wendypb.WendyComEnrollmentChallengeParams{StatusOnly: statusOnly},
		},
	}, timeout)
	if err != nil {
		return nil, err
	}
	if err := resultToError(resp.Result); err != nil {
		return nil, fmt.Errorf("firmware rejected the PKI enrollment challenge (%s): %w; the device needs PKI-enabled Wendy Lite firmware with enrollment support on the selected transport; for a simulator, use a PKI-enabled ESP32-C6 image", resp.Result.String(), err)
	}
	challenge := resp.GetEnrollmentChallenge()
	if challenge == nil {
		return nil, fmt.Errorf("device returned no enrollment challenge")
	}
	return challenge, nil
}

// ResetEnrollment clears enrollment over physical USB. Firmware validates the
// hardware ID and its current challenge, and preserves unrelated configuration.
// The caller must revoke Cloud credentials first and reboot after confirmation.
func (c *WendyLiteClient) ResetEnrollment(deviceID, nonceHex string) error {
	if strings.TrimSpace(deviceID) == "" {
		return fmt.Errorf("missing device ID for enrollment reset")
	}
	nonce, err := hex.DecodeString(nonceHex)
	if err != nil || len(nonce) != 32 {
		return fmt.Errorf("invalid enrollment reset nonce")
	}
	resp, err := c.sendCommand(&wendypb.WendyComCommand{
		RequestId: c.requestIdGen.Add(1),
		Params: &wendypb.WendyComCommand_EnrollmentReset{
			EnrollmentReset: &wendypb.WendyComEnrollmentResetParams{ExpectedDeviceId: deviceID, NonceHex: nonceHex},
		},
	}, 2*time.Minute)
	if err != nil {
		return err
	}
	if err := resultToError(resp.Result); err != nil {
		return fmt.Errorf("firmware rejected enrollment reset (%s): %w", resp.Result.String(), err)
	}
	return nil
}

// deviceTLSConfig verifies the device against chain and presents cert unchanged.
// Callers supply the operator's own intermediates in cert; the device trust
// bundle may belong to a different authority and must not be sent as that chain.
// It is the one device verifier for relay, LAN and BLE. A non-nil lite starts
// here, before dialing, in its own goroutine under ctx; only a board issued by
// the Lite Device CA waits for it, so a board under the session CA never waits
// on PKI reachability.
func deviceTLSConfig(ctx context.Context, cert tls.Certificate, chain, deviceID string, lite LiteDeviceCAChain, fallback LiteOperatorLeaf) (*tls.Config, error) {
	return literelay.DeviceTLSConfig(ctx, cert, chain, deviceID, lite, fallback)
}

func (c *WendyLiteClient) ConnectWithPKIAuthentication(address string, cert tls.Certificate, chain, deviceID string, lite LiteDeviceCAChain) error {
	return c.ConnectWithPKIAuthenticationContext(context.Background(), address, cert, chain, deviceID, lite, nil)
}

// ConnectWithPKIAuthenticationContext bounds connection establishment and both
// the TLS and WendyCom handshakes by ctx. lite may be nil (see deviceTLSConfig).
// fallback may supply a Lite leaf when the board cannot verify cert.
func (c *WendyLiteClient) ConnectWithPKIAuthenticationContext(ctx context.Context, address string, cert tls.Certificate, chain, deviceID string, lite LiteDeviceCAChain, fallback LiteOperatorLeaf) error {
	cfg, err := deviceTLSConfig(ctx, cert, chain, deviceID, lite, fallback)
	if err != nil {
		return err
	}
	return c.connectTLSContext(ctx, address, cfg)
}

// connectTLSContext uses an already configured verifier for the TLS handshake,
// then establishes WendyCom under the same cancellation context.
func (c *WendyLiteClient) connectTLSContext(ctx context.Context, address string, cfg *tls.Config) error {
	return c.connectTLSWithDialerContext(ctx, address, cfg, nil)
}

func (c *WendyLiteClient) connectTLSWithDialerContext(ctx context.Context, address string, cfg *tls.Config, dial func(context.Context, string, string) (net.Conn, error)) error {
	conn, err := dialAuthenticatedTLSWithDialer(ctx, address, cfg, 15*time.Second, 60*time.Second, dial)
	if err != nil {
		return fmt.Errorf("connect (mTLS): %w", err)
	}
	stopCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer stopCancel()
	c.link = newDirectLink(conn)
	// TLS1.3 clients can finish before the server has received and verified
	// their certificate flight. Across BLE that work can outlast a local
	// protocol RTT; keep caller cancellation and a finite radio budget.
	if err := c.handshakeWithin(60 * time.Second); err != nil {
		c.link.close()
		c.link = nil
		return fmt.Errorf("handshake: %w", err)
	}
	c.peerCert = conn.ConnectionState().PeerCertificates[0]
	c.startReadLoop()
	return nil
}

// TCP setup and certificate flights have different budgets. A TCP endpoint
// can terminate beyond BLE mesh hops, even when its first hop is a LAN proxy.
func dialAuthenticatedTLS(ctx context.Context, address string, cfg *tls.Config, tcpBudget, tlsBudget time.Duration) (*tls.Conn, error) {
	return dialAuthenticatedTLSWithDialer(ctx, address, cfg, tcpBudget, tlsBudget, nil)
}

func dialAuthenticatedTLSWithDialer(ctx context.Context, address string, cfg *tls.Config, tcpBudget, tlsBudget time.Duration, dial func(context.Context, string, string) (net.Conn, error)) (*tls.Conn, error) {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	setup, cancelDial := context.WithTimeout(ctx, tcpBudget)
	raw, err := dial(setup, "tcp", address)
	cancelDial()
	if err != nil {
		return nil, err
	}
	secure := tls.Client(raw, cfg)
	handshake, cancel := context.WithTimeout(ctx, tlsBudget)
	defer cancel()
	if err := secure.HandshakeContext(handshake); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return secure, nil
}

const sensorSourceTCPDialTimeout = 15 * time.Second
const sensorSourceTLSSetupTimeout = 60 * time.Second

// SensorSourceSetupTimeout bounds a native source connection's TCP dial and
// authenticated TLS/WendyCom setup. C6 certificate flights on a routed BLE
// endpoint take about 29–33 seconds; established SensorLink I/O has its own
// shorter request deadlines.
const SensorSourceSetupTimeout = sensorSourceTCPDialTimeout + sensorSourceTLSSetupTimeout

// ConnectSensorSource authenticates a pinned SensorLink source using this
// consumer's device identity. The source limits device callers to SensorLink.
func (c *WendyLiteClient) ConnectSensorSource(ctx context.Context, address string, cert tls.Certificate, chain, principal string) error {
	return c.ConnectSensorSourceWithLiteIssuers(ctx, address, cert, chain, principal, "")
}

// ConnectSensorSourceWithLiteIssuers adds provisioned, untrusted issuer
// candidates for a classical source and enables leaf-only WendyCom TLS.
func (c *WendyLiteClient) ConnectSensorSourceWithLiteIssuers(ctx context.Context, address string, cert tls.Certificate, chain, principal, liteIssuers string) error {
	return c.connectSensorSourceWithBudgets(ctx, address, cert, chain, principal, liteIssuers, sensorSourceTCPDialTimeout, sensorSourceTLSSetupTimeout)
}

func (c *WendyLiteClient) connectSensorSourceWithBudgets(ctx context.Context, address string, cert tls.Certificate, chain, principal, liteIssuers string, tcpBudget, tlsBudget time.Duration) error {
	if len(cert.Certificate) == 0 {
		return fmt.Errorf("missing consumer certificate")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return err
	}
	own, ok, err := certs.IdentityFromCert(leaf)
	if err != nil || !ok || own.EntityType != certs.EntityAsset || own.TenantUUID == "" {
		return fmt.Errorf("SensorLink requires a tenant-scoped consumer device identity")
	}
	expected, err := certs.ParseDevicePrincipal(principal)
	if err != nil || principal != certs.DeviceSPIFFEURI(expected.TenantUUID, expected.EntityID) || !expected.Scope().Matches(own.Scope()) {
		return fmt.Errorf("SensorLink source must be a device in the consumer's tenant")
	}
	verify, err := certs.BuildServerVerifyConnection(certs.ServerVerifyOpts{ChainPEM: chain, ExpectedIdentity: &expected})
	if err != nil {
		return err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		InsecureSkipVerify: true, // VerifyConnection authenticates the full chain and exact device principal.
		VerifyConnection:   verify}
	known, err := certs.ParseCertsFromPEM([]byte(chain))
	if err != nil {
		return err
	}
	material := meshalpn.NewCertificates(cert, known)
	if liteIssuers != "" {
		now := time.Now()
		bundle, err := certs.ParseCertsFromPEM([]byte(liteIssuers))
		if err == nil {
			if path, window, err := estcacerts.LitePathForEnrolledPeer(bundle, chain, own.TenantUUID, now); err == nil {
				material.SetLiteIssuers(path, window.NotBefore, window.NotAfter)
				// This pinned source's candidates were validated independently.
				// A failure learning issuers for another peer must not push the
				// constrained source back into a full certificate exchange.
				material.SetRecovery(&meshalpn.Recovery{})
			}
		}
	}
	material.ConfigureClient(cfg, meshalpn.WendyCom)
	dialCtx, cancelDial := context.WithTimeout(ctx, tcpBudget)
	raw, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", address)
	cancelDial()
	if err != nil {
		return fmt.Errorf("connect SensorLink (mTLS): %w", err)
	}
	// TCP connection establishment and certificate delivery across routed BLE
	// have separate ceilings. TLS 1.3's client can finish before the source
	// has verified its certificate flight, so include the WendyCom exchange
	// in this same finite authenticated setup budget.
	setup, cancel := context.WithTimeout(ctx, tlsBudget)
	defer cancel()
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(setup); err != nil {
		raw.Close()
		return fmt.Errorf("connect SensorLink (mTLS): %w", err)
	}
	stop := context.AfterFunc(setup, func() { raw.Close() })
	defer stop()
	c.link = newDirectLink(conn)
	deadline, _ := setup.Deadline()
	if err := c.handshakeWithin(time.Until(deadline)); err != nil {
		c.link.close()
		c.link = nil
		if setup.Err() != nil {
			err = setup.Err()
		} else if rejection := sourceCertificateRejection(err); rejection != nil {
			return fmt.Errorf("SensorLink handshake: %w (%s): %w", rejection, describeRejection(leaf, conn.ConnectionState().PeerCertificates), err)
		}
		return fmt.Errorf("SensorLink handshake: %w", err)
	}
	if !stop() || setup.Err() != nil {
		c.link.close()
		c.link = nil
		return fmt.Errorf("SensorLink handshake: %w", setup.Err())
	}
	c.peerCert = conn.ConnectionState().PeerCertificates[0]
	c.startReadLoop()
	return nil
}
