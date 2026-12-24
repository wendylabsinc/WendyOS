package mcusource

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
)

// ErrSourceRejectedCertificate reports that a source refused this agent's
// certificate.
var ErrSourceRejectedCertificate = liteclient.ErrSourceRejectedCertificate

// ErrSourceMayHaveRejectedCertificate reports an ambiguous TLS read failure
// while connecting to a source.
var ErrSourceMayHaveRejectedCertificate = liteclient.ErrSourceMayHaveRejectedCertificate

const (
	// Wendy Lite TLS and protocol handshakes need their own connection budget.
	wendycomConnectTimeout = 15 * time.Second
	// wendycomManifestTimeout bounds the manifest round trip after connection.
	wendycomManifestTimeout = 3 * time.Second
	// wendycomSubscribeTimeout bounds the Subscribe round trip; the stream
	// context carries no deadline of its own.
	wendycomSubscribeTimeout = 3 * time.Second
	// wendycomUnsubscribeTimeout bounds the best-effort Unsubscribe on
	// teardown, which Runner.Stop ends up waiting for.
	wendycomUnsubscribeTimeout = time.Second
	// wendycomPingTimeout bounds the wait for a board's answer to one ping.
	// An answer that takes longer says nothing useful of its clock.
	wendycomPingTimeout = 2 * time.Second
	// wendycomPingsUnanswered is how many pings in a row go unanswered
	// before the transport says so. It keeps pinging.
	wendycomPingsUnanswered = 3
)

// wendycomClient is the part of liteclient.WendyLiteClient the transport
// uses, so tests can drive the transport without a device.
type wendycomClient interface {
	GetSensorManifest(timeout time.Duration) (*sensorlinkpb.SensorManifest, error)
	SensorLinkSubscribe(channelIDs []uint32, timeout time.Duration) error
	SensorLinkUnsubscribe(channelIDs []uint32, timeout time.Duration) error
	AddSensorDataListener(fn func(*sensorlinkpb.SensorData)) func()
	ClockPing(ctx context.Context, timeout time.Duration) (liteclient.ClockPing, error)
	PeerCertificate() *x509.Certificate
	Done() <-chan struct{}
	Close() error
}

// wendycomTransport implements SensorTransport over WendyCom, the protocol
// Wendy Lite boards speak. Unlike tcpTransport it keeps one connection for
// both the manifest and the stream: a WendyCom handshake is costly on an
// ESP32.
type wendycomTransport struct {
	logger             *zap.Logger
	connect            func(context.Context) (wendycomClient, error)
	sourceAssetID      int32 // the asset the board's certificate must name
	sourcePrincipalURI string
	// bracketed takes each ping the board answered with its clock's readings;
	// nil when nothing places the board's frames by them. Set before a stream
	// is opened (clockTransport).
	bracketed func(sensorlink.ClockBracket)

	mu     sync.Mutex
	client wendycomClient // nil until the first successful connect
	closed bool

	closeOnce sync.Once
	closeErr  error
}

// NewWendyComTransport reaches a Wendy Lite board over LAN at addr, over
// mutual TLS with the agent's own identity: the same credentials the CLI
// presents to a board (providers.connectWithCLIIdentities), its certificate
// as the client certificate and its issuer chain as the roots the board's
// certificate must chain to.
//
// ConnectWithMutualAuthentication only checks that the board's certificate
// chains to the agent's CA, so the transport also refuses a board whose
// certificate does not name p.SourceAssetID, as mtlsDialer does for the other
// transports.
func NewWendyComTransport(logger *zap.Logger, certPEM, chainPEM, keyPEM string, p SensorPairing, addr, liteIssuers string) (SensorTransport, error) {
	if p.SourcePrincipalURI != "" {
		if err := p.Validate(); err != nil {
			return nil, err
		}
	}
	if certPEM == "" || keyPEM == "" {
		return nil, errors.New("mcusource: agent has no mTLS identity (not provisioned)")
	}
	if chainPEM == "" {
		return nil, errors.New("mcusource: agent has no CA chain to verify a Wendy Lite board against")
	}
	return &wendycomTransport{
		logger:             logger.With(zap.String("name", p.Name), zap.String("source", p.Key()), zap.String("addr", addr)),
		sourceAssetID:      p.SourceAssetID,
		sourcePrincipalURI: p.SourcePrincipalURI,
		connect: func(ctx context.Context) (wendycomClient, error) {
			cert, err := certs.TLSKeyPair(certPEM, chainPEM, keyPEM)
			if err != nil {
				return nil, fmt.Errorf("mcusource: wendycom client certificate: %w", err)
			}
			if p.SourcePrincipalURI != "" {
				c := liteclient.NewWendyLiteClient()
				if err := c.ConnectSensorSourceWithLiteIssuers(ctx, addr, cert, chainPEM, p.SourcePrincipalURI, liteIssuers); err != nil {
					return nil, err
				}
				return c, nil
			}
			rootCAs := x509.NewCertPool()
			if certs.AppendChainToPool(rootCAs, chainPEM) == 0 {
				return nil, errors.New("mcusource: wendycom: no parseable certificate in the agent's CA chain")
			}
			c := liteclient.NewWendyLiteClient()
			err = c.ConnectWithMutualAuthenticationContext(ctx, addr, cert, *rootCAs)
			if err != nil {
				return nil, fmt.Errorf("mcusource: wendycom connect %s: %w", addr, err)
			}
			return c, nil
		},
	}, nil
}

// certAssetID returns the asset ID a board's certificate names, read the
// same way mtls.NewClientTLSConfigExpectingIdentity reads a peer agent's.
func certAssetID(leaf *x509.Certificate) (int32, bool) {
	if leaf == nil {
		return 0, false
	}
	ident, found, err := certs.IdentityFromCert(leaf)
	if err != nil || !found || ident.EntityType != certs.EntityAsset {
		return 0, false
	}
	id, err := strconv.ParseInt(ident.EntityID, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(id), true
}

// checkPeer refuses a connection to any board but the paired one.
func (t *wendycomTransport) checkPeer(c wendycomClient) error {
	if t.sourcePrincipalURI != "" {
		leaf := c.PeerCertificate()
		if leaf == nil {
			return errors.New("mcusource: source presented no verified certificate")
		}
		identity, ok, err := certs.IdentityFromCert(leaf)
		if err != nil || !ok || identity.Principal != t.sourcePrincipalURI {
			return errors.New("mcusource: source certificate does not match paired device")
		}
		return nil
	}
	id, ok := certAssetID(c.PeerCertificate())
	if !ok {
		return errors.New("mcusource: wendycom board presented no asset identity")
	}
	if id != t.sourceAssetID {
		return fmt.Errorf("mcusource: wendycom board is asset %d, want %d", id, t.sourceAssetID)
	}
	return nil
}

// Connect lets the supervisor establish the shared connection before starting
// its shorter manifest timeout.
func (t *wendycomTransport) Connect(ctx context.Context) error {
	_, err := t.clientFor(ctx)
	return err
}

// clientFor returns the transport's connection, opening it on first use.
// Connection setup honors cancellation and finishes before returning, so a
// failed attempt cannot leave another handshake running during the next retry.
// A connection to the wrong board is closed and not kept.
func (t *wendycomTransport) clientFor(ctx context.Context) (wendycomClient, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("mcusource: wendycom transport closed")
	}
	if t.client != nil {
		return t.client, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	budget := wendycomConnectTimeout
	if t.sourcePrincipalURI != "" {
		budget = liteclient.SensorSourceSetupTimeout
	}
	connectCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	c, err := t.connect(connectCtx)
	if connectCtx.Err() != nil {
		if c != nil {
			c.Close()
		}
		return nil, fmt.Errorf("mcusource: wendycom connect: %w", connectCtx.Err())
	}
	if err != nil {
		return nil, err
	}
	if err := t.checkPeer(c); err != nil {
		c.Close()
		return nil, err
	}
	t.client = c
	return c, nil
}

func (t *wendycomTransport) FetchManifest(ctx context.Context) (*sensorlinkpb.SensorManifest, error) {
	c, err := t.clientFor(ctx)
	if err != nil {
		return nil, err
	}
	// The client takes a timeout, not a context, and a timeout <= 0 would
	// mean no deadline at all.
	timeout := wendycomManifestTimeout
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		if timeout = time.Until(deadline); timeout <= 0 {
			return nil, fmt.Errorf("mcusource: wendycom manifest: %w", context.DeadlineExceeded)
		}
	}
	m, err := c.GetSensorManifest(timeout)
	if err != nil {
		return nil, fmt.Errorf("mcusource: wendycom manifest: %w", err)
	}
	return m, nil
}

func (t *wendycomTransport) Stream(ctx context.Context, channels []uint32) (<-chan *sensorlink.SensorFrame, func() error, error) {
	frames := make(channelFrameSink, sensorFIFOFrames)
	closeStream, err := t.streamFrames(ctx, channels, frames)
	if err != nil {
		return nil, nil, err
	}
	return frames, closeStream, nil
}

func (t *wendycomTransport) setClockBrackets(bracketed func(sensorlink.ClockBracket)) {
	t.bracketed = bracketed
}

// errNoClockFromPings ends the pinging of a board whose answers bring no
// reading of its clock.
var errNoClockFromPings = errors.New("mcusource: wendycom ping answer has no clock readings")

// pingClock pings the board at the pace a raw TCP source is pinged at and
// hands on each ping it answered with its clock's readings, until ctx is done.
// A ping is a command of its own beside the frames: the client sends it from
// this goroutine and its answer is one more message on the client's read
// loop, so no frame waits for a ping or its answer.
//
// It stops for the rest of the connection, saying so once, when the board
// refuses a peer's ping (firmware from before the ping reply) or answers
// without readings: the board's frames are then placed by their arrival, as
// they were before.
//
// It does not stop for pings left unanswered. Firmware that gives no clock
// still answers, so silence means a link that is slow or lossy now, and that
// can change while the connection lasts; a silent board costs one ping per
// period. One line says when wendycomPingsUnanswered in a row went
// unanswered, and one when the board answers: the first time, and again
// after such a run.
func (t *wendycomTransport) pingClock(ctx context.Context, c wendycomClient, bracketed func(sensorlink.ClockBracket)) {
	const placedByArrival = "; its samples are placed by their arrival"
	answered := false
	unanswered := 0
	sensorlink.RunPings(ctx, func() error {
		ping, err := c.ClockPing(ctx, wendycomPingTimeout)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, liteclient.ErrBadState):
			t.logger.Info("sensor source refuses a ping from this device, as firmware from before the ping reply does" + placedByArrival)
			return err
		case err != nil:
			if unanswered++; unanswered == wendycomPingsUnanswered {
				t.logger.Info("sensor source leaves pings unanswered; it is still pinged"+placedByArrival+" until it answers again",
					zap.Int("pings", unanswered), zap.Error(err))
			}
			return nil
		}
		// The answer's own ts_us is not used: the command carries no time,
		// and this end kept when it sent it.
		var readings sensorlinkpb.Ping
		if reply := ping.Reply; reply != nil {
			readings.RxUs, readings.TxUs = reply.RxUs, reply.TxUs
		}
		roundTrip := ping.Received.Sub(ping.Sent)
		bracket, ok := sensorlink.Bracket(&readings, ping.Sent, roundTrip)
		if !ok {
			t.logger.Info("sensor source answers a ping without its clock's readings" + placedByArrival)
			return errNoClockFromPings
		}
		switch {
		case !answered:
			t.logger.Info("sensor source answers pings with readings of its clock; its samples are placed by them",
				zap.Duration("round_trip", roundTrip))
		case unanswered >= wendycomPingsUnanswered:
			t.logger.Info("sensor source answers pings again; its samples are placed by the readings of its clock",
				zap.Duration("round_trip", roundTrip), zap.Int("unanswered", unanswered))
		}
		answered, unanswered = true, 0
		bracketed(bracket)
		return nil
	})
}

func (t *wendycomTransport) streamFrames(ctx context.Context, channels []uint32, frames frameSink) (func() error, error) {
	c, err := t.clientFor(ctx)
	if err != nil {
		return nil, err
	}
	s := &wendycomStream{
		logger: t.logger.With(zap.Uint32s("channels", append([]uint32(nil), channels...))),
		frames: frames,
	}
	// Listen before subscribing so the first frames are not lost.
	removeListener := c.AddSensorDataListener(s.deliver)
	if err := c.SensorLinkSubscribe(channels, wendycomSubscribeTimeout); err != nil {
		removeListener()
		return nil, fmt.Errorf("mcusource: wendycom subscribe: %w", err)
	}
	stop := make(chan struct{})
	pingCtx, stopPings := context.WithCancel(ctx)
	if t.bracketed != nil {
		go t.pingClock(pingCtx, c, t.bracketed)
	}
	go func() {
		// Frames carry no end-of-stream marker, so the stream ends when the
		// board drops off, when ctx is cancelled, or when closeFn runs.
		select {
		case <-c.Done():
		case <-ctx.Done():
		case <-stop:
		}
		stopPings()
		s.finish()
	}()
	var once sync.Once
	closeFn := func() error {
		once.Do(func() {
			stopPings()
			removeListener()
			s.finish()
			close(stop)
			select {
			case <-c.Done():
			default:
				// Best effort: Close follows, and the board drops its
				// subscriptions when the connection goes, but this stops the
				// capture right away.
				if err := c.SensorLinkUnsubscribe(channels, wendycomUnsubscribeTimeout); err != nil {
					s.logger.Debug("sensor wendycom unsubscribe failed", zap.Error(err))
				}
			}
		})
		return nil
	}
	return closeFn, nil
}

func (t *wendycomTransport) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.closed = true
		if t.client != nil {
			t.closeErr = t.client.Close()
		}
	})
	return t.closeErr
}

// wendycomStream feeds one Stream's frames channel from the client's read
// loop, reassembling the SensorData chunks a board splits its frames into.
type wendycomStream struct {
	logger *zap.Logger
	frames frameSink

	// mu orders deliver against finish. A deliver can still be running after
	// its listener is removed — the client dispatches to a snapshot of its
	// listeners without a lock — and it must never send on a closed channel.
	mu                    sync.Mutex
	closed                bool
	asm                   sensorlink.Assembler
	dropped, droppedTotal uint64
	lastDropLog           time.Time
}

// deliver runs on the client's read loop, so it must never block. The sink
// applies the caller's queue policy only after a whole frame is reassembled;
// replacing a camera frame never discards just one of its chunks.
func (s *wendycomStream) deliver(d *sensorlinkpb.SensorData) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	f := s.asm.Add(d)
	if f == nil {
		return
	}
	discarded := uint64(s.frames.offer(f))
	s.dropped += discarded
	s.droppedTotal += discarded
	// Warn immediately on the first drop, then aggregate at most once per
	// interval, as grpcTransport does.
	if s.dropped > 0 && (s.lastDropLog.IsZero() || time.Since(s.lastDropLog) >= grpcDropLogInterval) {
		s.logDropsLocked()
	}
}

// finish closes frames once, flushing any drop count not yet logged.
func (s *wendycomStream) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.frames.finish()
	s.logDropsLocked()
}

func (s *wendycomStream) logDropsLocked() {
	if s.dropped == 0 {
		return
	}
	s.logger.Warn("sensor wendycom stream dropped frames under backpressure",
		zap.Uint64("dropped", s.dropped),
		zap.Uint64("dropped_total", s.droppedTotal))
	s.dropped = 0
	s.lastDropLog = time.Now()
}
