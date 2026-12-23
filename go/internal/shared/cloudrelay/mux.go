package cloudrelay

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"google.golang.org/grpc"
)

// TCPMuxFeature is advertised by agents that carry many TCP connections to
// one authorized port in a single relay session (OpenTCPMux).
const TCPMuxFeature = "cloud-relay-tcp-mux"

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
	return s.Conn(), expires, nil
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://wendy-forward/", body)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := m.cc.RoundTrip(req)
	if err != nil {
		cancel()
		return nil, err
	}
	return &muxConn{ReadCloser: resp.Body, toDevice: toDevice, cancel: cancel, route: m.route}, nil
}

// muxConn is one stream. CloseWrite ends the request body: the device sees
// EOF and the response keeps flowing.
type muxConn struct {
	io.ReadCloser
	toDevice *io.PipeWriter
	cancel   context.CancelFunc
	route    Route
}

func (c *muxConn) Write(p []byte) (int, error) { return c.toDevice.Write(p) }
func (c *muxConn) CloseWrite() error           { return c.toDevice.Close() }
func (c *muxConn) Route() Route                { return c.route }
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
	conn := tls.Server(session.Conn(), cfg)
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
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		log.Info("cloud relay forwarded connection", zap.Error(err))
		return
	}
	go func() {
		_, _ = io.Copy(local, r.Body)
		if tcp, ok := local.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	n, err := io.Copy(flushWriter{w, rc}, local)
	log.Info("cloud relay forwarded connection", zap.Int64("bytes_to_caller", n), zap.Error(err))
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
