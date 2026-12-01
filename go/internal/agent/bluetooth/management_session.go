package bluetooth

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

const maxFrameSize = 65536

// managementHandshakes bounds the channels that have not authenticated yet. An
// authenticated session is no longer in it.
type managementHandshakes struct {
	limit       int           // pending handshakes; a newer channel ends the oldest
	firstFlight time.Duration // for the peer's first bytes to arrive
	timeout     time.Duration // for a handshake that is progressing

	mu      sync.Mutex
	pending []*context.CancelFunc // oldest first
}

// admit registers a pending handshake and returns its removal. At the limit it
// ends the oldest one, so channels that stall cannot keep a newer one out.
func (h *managementHandshakes) admit(end context.CancelFunc) (remove func()) {
	entry := &end
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.pending); n > 0 && n >= h.limit {
		(*h.pending[0])()
		h.pending = slices.Delete(h.pending, 0, 1)
	}
	h.pending = append(h.pending, entry)
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if i := slices.Index(h.pending, entry); i >= 0 {
			h.pending = slices.Delete(h.pending, i, i+1)
		}
	}
}

// firstFlightConn records whether the peer has delivered any bytes.
type firstFlightConn struct {
	net.Conn
	arrived atomic.Bool
}

func (c *firstFlightConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.arrived.Store(true)
	}
	return n, err
}

// serveManagementStream is the production command loop, independent of the
// radio socket adapter so its TLS admission and framing can be tested directly.
func serveManagementStream(ctx context.Context, rawConn net.Conn, logger *zap.Logger, d *Dispatcher, tlsConfig *tls.Config, handshakes *managementHandshakes) {
	conn := &firstFlightConn{Conn: rawConn}
	tlsConn := tls.Server(conn, tlsConfig)
	defer tlsConn.Close()

	// Ending handshakeCtx closes the connection under a handshake in flight and
	// does nothing once it has completed, so the deadline, the first-flight
	// timer and a newer channel can only end a peer that has not authenticated.
	handshakeCtx, endHandshake := context.WithTimeout(ctx, handshakes.timeout)
	remove := handshakes.admit(endHandshake)
	silent := time.AfterFunc(handshakes.firstFlight, func() {
		if !conn.arrived.Load() {
			endHandshake()
		}
	})
	err := tlsConn.HandshakeContext(handshakeCtx)
	silent.Stop()
	remove()
	ended := handshakeCtx.Err() != nil
	endHandshake()
	if err != nil {
		if ended {
			// Debug, so channels that never authenticate cannot fill the journal.
			logger.Debug("BLE management channel closed before authenticating", zap.Error(err), zap.Bool("received_data", conn.arrived.Load()))
		} else {
			logger.Warn("BLE mTLS handshake failed", zap.Error(err))
		}
		return
	}

	// A successful operator handshake cannot keep management authority alive
	// after the presented credential expires. Closing also interrupts an idle read.
	if peers := tlsConn.ConnectionState().PeerCertificates; len(peers) != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, peers[0].NotAfter)
		defer cancel()
	}
	stop := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	defer stop()
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Cancellation/credential expiry closes rawConn through AfterFunc.
		// A polling read timeout could discard part of a framed message and
		// reinterpret its remaining body as a new frame header.
		payload, err := readMessageFromConn(tlsConn)
		if err != nil {
			return
		}

		var cmd agentpb.BluetoothCommand
		if err := proto.Unmarshal(payload, &cmd); err != nil {
			writeErrFrameToConn(tlsConn, logger, "malformed protobuf")
			return
		}

		resp := d.Dispatch(ctx, &cmd)
		respBytes, err := proto.Marshal(resp)
		if err != nil {
			writeErrFrameToConn(tlsConn, logger, "marshal error")
			return
		}
		if err := writeFrameToConn(tlsConn, respBytes); err != nil {
			return
		}
	}
}

// readMessageFromConn reads one length-prefixed message from a stream reader.
// The format is: 2-byte big-endian length | payload bytes.
func readMessageFromConn(r io.Reader) ([]byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	msgLen := binary.BigEndian.Uint16(header[:])
	if msgLen == 0 {
		return nil, fmt.Errorf("empty message")
	}
	if int(msgLen) > maxFrameSize-2 {
		return nil, fmt.Errorf("message too large: %d bytes", msgLen)
	}
	body := make([]byte, msgLen)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

func writeFrameToConn(w io.Writer, data []byte) error {
	if len(data) > maxFrameSize-2 {
		return fmt.Errorf("frame too large: %d bytes", len(data))
	}
	frame := make([]byte, 2+len(data))
	binary.BigEndian.PutUint16(frame[:2], uint16(len(data)))
	copy(frame[2:], data)
	_, err := w.Write(frame)
	return err
}

func writeErrFrameToConn(w io.Writer, logger *zap.Logger, msg string) {
	resp := errResp(msg)
	if b, err := proto.Marshal(resp); err == nil {
		if wErr := writeFrameToConn(w, b); wErr != nil {
			logger.Debug("l2cap write error frame failed", zap.Error(wErr))
		}
	}
}
