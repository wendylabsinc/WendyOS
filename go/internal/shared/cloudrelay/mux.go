package cloudrelay

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
)

// TCPMuxFeature is advertised by agents that carry many TCP connections to
// one authorized port in a single relay session (OpenTCPMux).
const TCPMuxFeature = "cloud-relay-tcp-mux"

// Peers that echo this header use length-prefixed response data and in-band
// half-close and upload confirmation. Older peers keep the raw HTTP body.
const muxResponseFrames = "Wendy-Tunnel-Response-Frames"

const (
	muxResponseFIN = 0
	muxUploadSent  = ^uint32(0)
)

// muxPreamble is a multiplexed session's first caller frame. The agent then
// runs the endpoint mTLS handshake and serves each HTTP/2 stream as one
// connection to the session's authorized port. Any other first frame is the
// start of one raw connection, as before.
var muxPreamble = []byte("wendy-tcp-mux/1\n")

// rawPreamble is the first caller frame of one raw connection to an agent
// that advertises TCPMuxFeature (OpenRawTCP). The agent drops it and dials
// the port at once.
var rawPreamble = []byte("wendy-tcp-raw/1\n")

// muxWait is how long a mux-capable agent waits for the caller's first frame
// before it dials the port for one raw connection. A caller that sends neither
// preamble (a CLI or desktop app from before them) waits this long once per
// connection when the server speaks first, such as VNC, MySQL or SMTP.
const muxWait = 2 * time.Second

// OpenRawTCP is OpenTCPWithHalfClose for a device whose authenticated
// GetAgentVersion advertises TCPMuxFeature: its first frame lets the agent
// dial the port without waiting muxWait for a mux preamble.
func OpenRawTCP(ctx, authCtx context.Context, cloudConn *grpc.ClientConn, verifier *Verifier, assetID, service string, signRequest func([]byte) ([]byte, error)) (net.Conn, error) {
	s, err := openPortSession(ctx, authCtx, cloudConn, verifier, assetID, service, pb.DialTransport_DIAL_TRANSPORT_TCP, signRequest)
	if err != nil {
		return nil, err
	}
	if err := s.Send(rawPreamble, false); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s.Conn(), nil
}

// OpenTCPMux joins one relay session to a TCP service for a multiplexed
// forward. It returns the session's byte stream, on which the caller runs the
// endpoint mTLS handshake and then NewMuxClient, and when the relay ends.
func OpenTCPMux(ctx, authCtx context.Context, cloudConn *grpc.ClientConn, verifier *Verifier, assetID, service string, signRequest func([]byte) ([]byte, error)) (net.Conn, time.Time, error) {
	s, err := openPortSession(ctx, authCtx, cloudConn, verifier, assetID, service, pb.DialTransport_DIAL_TRANSPORT_TCP, signRequest)
	if err != nil {
		return nil, time.Time{}, err
	}
	if err := s.Send(muxPreamble, false); err != nil {
		_ = s.Close()
		return nil, time.Time{}, err
	}
	expires, _ := s.ctx.Deadline()
	return s.tcpConn(false), expires, nil
}

// MuxClient opens connections inside one multiplexed relay session.
type MuxClient struct {
	cc      *http2.ClientConn
	expires time.Time
	route   Route
}

// NewMuxClient starts HTTP/2 over conn, the secured stream of OpenTCPMux.
func NewMuxClient(conn net.Conn, expires time.Time, route Route) (*MuxClient, error) {
	cc, err := new(http2.Transport).NewClientConn(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &MuxClient{cc: cc, expires: expires, route: route}, nil
}

// Usable reports whether a new connection may start in this session: it is
// open and its relay has more than margin left.
func (m *MuxClient) Usable(margin time.Duration) bool {
	return m.cc.CanTakeNewRequest() && time.Until(m.expires) > margin
}

func (m *MuxClient) Close() error { return m.cc.Close() }

// Shutdown closes the session once its connections end, without waiting.
func (m *MuxClient) Shutdown() { go func() { _ = m.cc.Shutdown(context.Background()) }() }

// Dial opens one connection to the session's port. It ends with ctx. A device
// that cannot reach its port ends the connection without a byte, as a raw
// session does.
func (m *MuxClient) Dial(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	body, toDevice := io.Pipe()
	c := &muxConn{toDevice: toDevice, cancel: cancel, route: m.route, done: make(chan struct{})}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://wendy-forward/", body)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set(muxResponseFrames, "1")
	resp, err := m.cc.RoundTrip(req)
	if err != nil {
		cancel()
		return nil, err
	}
	c.ReadCloser = resp.Body
	if resp.Header.Get(muxResponseFrames) == "1" {
		c.framed = true
		reader, writer := io.Pipe()
		c.ReadCloser = reader
		go c.readFrames(resp.Body, writer)
	}
	return c, nil
}

// muxConn is one stream. CloseWrite ends the request body: the device sees
// EOF and the response keeps flowing.
type muxConn struct {
	io.ReadCloser
	toDevice      *io.PipeWriter
	cancel        context.CancelFunc
	route         Route
	done          chan struct{}
	framed        bool
	onPayloadSent atomic.Pointer[func()]
	cleanEnd      atomic.Bool
}

func (c *muxConn) Write(p []byte) (int, error) {
	return c.toDevice.Write(p)
}
func (c *muxConn) CloseWrite() error            { return c.toDevice.Close() }
func (c *muxConn) Route() Route                 { return c.route }
func (c *muxConn) Done() <-chan struct{}        { return c.done }
func (c *muxConn) ObservePayloadSent(fn func()) { c.onPayloadSent.Store(&fn) }
func (c *muxConn) DirectionalReadEOF() bool     { return c.framed }
func (c *muxConn) cleanReadEnd() bool           { return c.cleanEnd.Load() }

func (c *muxConn) waitForForwardEnd(ctx context.Context) {
	if c.framed {
		select {
		case <-ctx.Done():
		case <-c.done:
		}
	}
}

func (c *muxConn) payloadSent() {
	if observe := c.onPayloadSent.Load(); observe != nil {
		(*observe)()
	}
}

func (c *muxConn) readFrames(body io.ReadCloser, toLocal *io.PipeWriter) {
	defer body.Close()
	defer close(c.done)
	defer c.toDevice.Close()
	fin := false
	for {
		var header [4]byte
		if _, err := io.ReadFull(body, header[:]); err != nil {
			if err == io.EOF {
				if fin {
					c.cleanEnd.Store(true)
				} else {
					err = io.ErrUnexpectedEOF
				}
			}
			_ = toLocal.CloseWithError(err)
			return
		}
		switch n := binary.BigEndian.Uint32(header[:]); n {
		case muxResponseFIN:
			if fin {
				return
			}
			fin = true
			_ = toLocal.Close()
		case muxUploadSent:
			c.payloadSent()
		default:
			if fin || n > 65536 {
				_ = toLocal.CloseWithError(fmt.Errorf("invalid multiplexed tunnel response frame"))
				return
			}
			if _, err := io.CopyN(toLocal, body, int64(n)); err != nil {
				if err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				_ = toLocal.CloseWithError(err)
				return
			}
		}
	}
}

func (c *muxConn) Close() error {
	c.cancel()
	_ = c.toDevice.Close()
	return c.ReadCloser.Close()
}
func (c *muxConn) LocalAddr() net.Addr              { return muxAddr{} }
func (c *muxConn) RemoteAddr() net.Addr             { return muxAddr{} }
func (c *muxConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (c *muxConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (c *muxConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type muxAddr struct{}

func (muxAddr) Network() string { return "wendy-relay" }
func (muxAddr) String() string  { return "wendy-relay" }

// serveMux runs the endpoint mTLS handshake on a multiplexed session and
// serves each stream as one connection to the authorized port. The session's
// grant authorized that port; the handshake adds the operator check of the
// agent's management TLS.
func (a *Agent) serveMux(session *Session, c claims, d *pb.DialInstruction) error {
	cfg, err := a.ForwardTLS()
	if err != nil {
		return err
	}
	conn := tls.Server(session.tcpConn(false), cfg)
	defer conn.Close()
	handshakeCtx, cancel := context.WithTimeout(session.ctx, 30*time.Second)
	err = conn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("forward mTLS handshake: %w", err)
	}
	host, port := d.Host, strconv.Itoa(int(d.Port))
	log := a.Logger.With(zap.String("session_id", c.Session), zap.String("service", string(d.ServiceDescriptor)))
	muxServer(cap(a.slots)).ServeConn(conn, &http2.ServeConnOpts{Context: session.ctx, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwardStream(w, r, host, port, log)
	})})
	return nil
}

// muxStreamBuffer is how many upload bytes one stream may have in flight.
const muxStreamBuffer = 256 << 10

// muxServer serves at most streams connections in one session. The session's
// receive window holds every stream's full window, so a device service that
// stops reading stalls only its own connection.
func muxServer(streams int) *http2.Server {
	return &http2.Server{MaxConcurrentStreams: uint32(streams), MaxUploadBufferPerStream: muxStreamBuffer, MaxUploadBufferPerConnection: int32(streams) * muxStreamBuffer}
}

// forwardStream relays one stream to a new local connection and records its
// outcome in the agent log, the per-connection record of a multiplexed forward.
func forwardStream(w http.ResponseWriter, r *http.Request, host, port string, log *zap.Logger) {
	local, err := dialLocalService(r.Context(), host, port, false)
	if err != nil {
		log.Info("cloud relay forwarded connection", zap.Error(err))
		return
	}
	defer local.Close()
	stop := context.AfterFunc(r.Context(), func() { _ = local.Close() })
	defer stop()
	rc := http.NewResponseController(w)
	framed := r.Header.Get(muxResponseFrames) == "1"
	if framed {
		w.Header().Set(muxResponseFrames, "1")
	}
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		log.Info("cloud relay forwarded connection", zap.Error(err))
		return
	}
	reply := &muxResponseWriter{out: flushWriter{w, rc}}
	uploaded := make(chan error, 1)
	go func() {
		var dst io.Writer = local
		if framed {
			dst = &muxUploadWriter{Writer: local, reply: reply}
		}
		_, err := io.Copy(dst, r.Body)
		if tcp, ok := local.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		uploaded <- err
		if err != nil {
			_ = local.Close()
		}
	}()
	var dst io.Writer = flushWriter{w, rc}
	if framed {
		dst = reply
	}
	n, err := io.Copy(dst, local)
	if framed {
		if err == nil {
			err = reply.send(muxResponseFIN, nil)
		}
		if err != nil {
			_ = r.Body.Close()
			_ = local.Close()
		}
		if uploadErr := <-uploaded; err == nil {
			err = uploadErr
		}
	}
	log.Info("cloud relay forwarded connection", zap.Int64("bytes_to_caller", n), zap.Error(err))
}

type muxResponseWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *muxResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.send(uint32(len(p)), p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *muxResponseWriter) send(size uint32, payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	record := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(payload)), size)
	_, err := w.out.Write(append(record, payload...))
	return err
}

type muxUploadWriter struct {
	io.Writer
	reply *muxResponseWriter
}

func (w *muxUploadWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 && w.reply != nil {
		ackErr := w.reply.send(muxUploadSent, nil)
		w.reply = nil
		if err == nil {
			err = ackErr
		}
	}
	return n, err
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}
