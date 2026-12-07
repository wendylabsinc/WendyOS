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

const (
	maxFrameSize = 65536
	// A pending handshake is written a piece at a time, so a certificate flight
	// that is still being sent keeps counting as progress.
	handshakeWritePiece = 1024
)

// managementHandshakes bounds the channels that have not authenticated yet. An
// authenticated session is no longer in it.
type managementHandshakes struct {
	limit   int           // pending handshakes across all peers
	idle    time.Duration // without bytes moving in either direction
	timeout time.Duration // for the whole handshake

	mu      sync.Mutex
	pending []*pendingHandshake // oldest first
}

// admit registers a pending handshake, or reports that the channel is refused.
//
// A peer has one pending handshake: its new channel replaces its own older one.
// Across peers, at the limit, a new channel replaces the oldest pending one
// whose peer has delivered nothing. A handshake that has started is never
// replaced by another peer, so without a silent one the newcomer is refused.
func (h *managementHandshakes) admit(p *pendingHandshake) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	replaced := slices.IndexFunc(h.pending, func(q *pendingHandshake) bool { return p.peer != "" && q.peer == p.peer })
	if replaced < 0 && len(h.pending) >= h.limit {
		replaced = slices.IndexFunc(h.pending, func(q *pendingHandshake) bool { return !q.delivered.Load() })
		if replaced < 0 {
			return false
		}
	}
	if replaced >= 0 {
		h.pending[replaced].end()
		h.pending = slices.Delete(h.pending, replaced, replaced+1)
	}
	h.pending = append(h.pending, p)
	return true
}

func (h *managementHandshakes) remove(p *pendingHandshake) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := slices.Index(h.pending, p); i >= 0 {
		h.pending = slices.Delete(h.pending, i, i+1)
	}
}

// pendingHandshake is a channel's connection while it authenticates. It records
// whether the peer has delivered anything and restarts the no-progress timer
// whenever bytes move in either direction.
type pendingHandshake struct {
	net.Conn
	peer      string             // the link it arrived on; empty matches no other channel
	end       context.CancelFunc // closes the connection under the handshake
	idle      time.Duration
	quiet     *time.Timer // ends the handshake once nothing has moved for idle
	delivered atomic.Bool // the peer has sent bytes
	settled   atomic.Bool // the handshake is over: only pass bytes through
}

func (p *pendingHandshake) Read(b []byte) (int, error) {
	n, err := p.Conn.Read(b)
	if n > 0 && !p.settled.Load() {
		p.delivered.Store(true)
		p.quiet.Reset(p.idle)
	}
	return n, err
}

func (p *pendingHandshake) Write(b []byte) (int, error) {
	if p.settled.Load() {
		return p.Conn.Write(b)
	}
	written := 0
	for written < len(b) {
		n, err := p.Conn.Write(b[written:min(written+handshakeWritePiece, len(b))])
		written += n
		if n > 0 {
			p.quiet.Reset(p.idle)
		} else if err == nil {
			err = io.ErrNoProgress
		}
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// serveManagementStream is the production command loop, independent of the
// radio socket adapter so its TLS admission and framing can be tested directly.
// peer identifies the link the channel arrived on, or is empty when unknown.
func serveManagementStream(ctx context.Context, rawConn net.Conn, peer string, logger *zap.Logger, d *Dispatcher, tlsConfig *tls.Config, handshakes *managementHandshakes) {
	// Ending handshakeCtx closes the connection under a handshake in flight and
	// does nothing once it has completed, so the deadlines and a replacing
	// channel can only end a peer that has not authenticated.
	handshakeCtx, endHandshake := context.WithTimeout(ctx, handshakes.timeout)
	conn := &pendingHandshake{Conn: rawConn, peer: peer, end: endHandshake, idle: handshakes.idle}
	if !handshakes.admit(conn) {
		endHandshake()
		logger.Debug("BLE management channel refused: every pending handshake is in progress")
		_ = rawConn.Close()
		return
	}
	conn.quiet = time.AfterFunc(handshakes.idle, endHandshake)
	tlsConn := tls.Server(conn, tlsConfig)
	defer tlsConn.Close()

	err := tlsConn.HandshakeContext(handshakeCtx)
	conn.settled.Store(true)
	conn.quiet.Stop()
	handshakes.remove(conn)
	ended := handshakeCtx.Err() != nil
	endHandshake()
	if err != nil {
		if ended {
			// Debug, so channels that never authenticate cannot fill the journal.
			logger.Debug("BLE management channel closed before authenticating", zap.Error(err), zap.Bool("received_data", conn.delivered.Load()))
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
