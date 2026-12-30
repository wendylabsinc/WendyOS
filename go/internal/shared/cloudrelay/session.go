package cloudrelay

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type Route string

const (
	RouteRelay  Route = "relay"
	RouteDirect Route = "direct"
)

func RouteOf(transport any) Route {
	if routed, ok := transport.(interface{ Route() Route }); ok {
		return routed.Route()
	}
	return RouteRelay
}

type Session struct {
	ctx        context.Context
	stream     pb.TunnelBrokerV2Service_JoinSessionClient
	cancel     context.CancelFunc
	conn       *grpc.ClientConn
	mu         sync.Mutex
	closed     bool
	direct     *directFrames
	readFIN    bool
	negotiated bool
	rawFINs    int
	rawReceipt atomic.Bool
}

func (s *Session) route() Route {
	if s.direct != nil {
		return RouteDirect
	}
	return RouteRelay
}

func join(ctx context.Context, broker *pb.BrokerInstance, artifact string, c claims, key, agreement *ecdsa.PrivateKey, role pb.JoinRole, dial func(string) (*grpc.ClientConn, error)) (*Session, error) {
	ctx, cancel := context.WithDeadline(ctx, usableUntil(c.RelayExp))
	ctx = metadata.NewOutgoingContext(ctx, metadata.MD{})
	conn, err := dial(broker.Endpoint)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &Session{ctx: ctx, cancel: cancel, conn: conn}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	// Admission must finish before the grant expires; the relay has a later deadline.
	timer := time.AfterFunc(time.Until(usableUntil(c.Exp)), cancel)
	defer timer.Stop()
	s.stream, err = pb.NewTunnelBrokerV2ServiceClient(conn).JoinSession(ctx)
	if err != nil {
		return nil, err
	}
	if err = s.stream.Send(&pb.JoinSessionRequest{Message: &pb.JoinSessionRequest_Open{Open: &pb.JoinOpen{SessionGrantJws: artifact, Role: role}}}); err != nil {
		return nil, err
	}
	msg, err := s.stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("joining Cloud relay: %w", err)
	}
	label := "caller"
	if role == pb.JoinRole_JOIN_ROLE_AGENT {
		label = "agent"
	}
	sig, err := proof(key, "join", c.Aud, c.Session, c.JTI, artifact, label, msg.GetChallenge())
	if err != nil {
		return nil, err
	}
	challenge := msg.GetChallenge()
	joinProof := &pb.JoinProof{ChallengeId: challenge.ChallengeId, Signature: sig}
	if directSupported && challenge.GetDirectSetupSupported() {
		if agreement == nil && role == pb.JoinRole_JOIN_ROLE_CALLER {
			agreement, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		}
		if agreement != nil {
			spki := publicDER(agreement)
			input := proofInput("join", c.Aud, c.Session, c.JTI, artifact, label, challenge)
			if sig, err := signProof(key, canonical([]byte("wendycloud.tunnel.v2/direct-join-proof/1"), input, spki)); err == nil {
				joinProof.Direct = &pb.DirectJoinProof{KeyAgreementPublicKeySpkiDer: spki, Signature: sig}
			}
		}
	}
	if err = s.stream.Send(&pb.JoinSessionRequest{Message: &pb.JoinSessionRequest_Proof{Proof: joinProof}}); err != nil {
		return nil, err
	}
	msg, err = s.stream.Recv()
	if err != nil {
		return nil, err
	}
	if msg.GetRefused() != nil {
		return nil, status.Error(codes.FailedPrecondition, "Cloud tunnel offer refused")
	}
	a := msg.GetAccepted()
	if a == nil || a.Role != role || a.RelayExpiresAt == nil || a.RelayExpiresAt.CheckValid() != nil || a.RelayExpiresAt.AsTime().Unix() != c.RelayExp {
		return nil, fmt.Errorf("invalid relay join acceptance")
	}
	timer.Stop()
	if start := a.GetDirect(); start != nil {
		if joinProof.Direct == nil {
			return nil, fmt.Errorf("unexpected Cloud direct setup")
		}
		if err := s.selectRoute(&directAttempt{start: start, claims: c, role: label, signing: key, agreement: agreement, grantHash: digest([]byte(artifact))}); err != nil {
			return nil, err
		}
		s.negotiated = true
	}
	ok = true
	return s, nil
}
func (s *Session) Close() error { s.cancel(); return s.conn.Close() }

// A negotiated raw TCP join sends one receipt, after sending its FIN and
// delivering the peer's FIN. The broker ends the join after both receipts.
func (s *Session) rawTCPFIN() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rawFINs++
	if s.rawFINs != 2 {
		return nil
	}
	s.rawReceipt.Store(true)
	return s.stream.CloseSend()
}

// The caller holds mu so the delimiter and body of each frame stay together.
func (s *Session) sendFrame(f *pb.TunnelFrame) error {
	if s.direct != nil {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		err := s.direct.send(f)
		if err == nil && f.GetHalfClose() {
			err = s.direct.stream.Close()
		}
		return err
	}
	return s.stream.Send(&pb.JoinSessionRequest{Message: &pb.JoinSessionRequest_Frame{Frame: f}})
}

func (s *Session) recvFrame() (*pb.TunnelFrame, error) {
	if s.direct != nil {
		f, err := s.direct.recv()
		if err == nil {
			err = s.ctx.Err()
		}
		return f, err
	}
	m, err := s.stream.Recv()
	if err != nil {
		return nil, err
	}
	return m.GetFrame(), nil
}

func (s *Session) Send(payload []byte, halfClose bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return io.ErrClosedPipe
	}
	for len(payload) > 0 {
		n := min(len(payload), 65536)
		if err := s.sendFrame(&pb.TunnelFrame{Frame: &pb.TunnelFrame_Data{Data: payload[:n]}}); err != nil {
			return err
		}
		payload = payload[n:]
	}
	if halfClose {
		s.closed = true
		return s.sendFrame(&pb.TunnelFrame{Frame: &pb.TunnelFrame_HalfClose{HalfClose: true}})
	}
	return nil
}
func (s *Session) Recv() ([]byte, bool, error) {
	if s.readFIN {
		<-s.ctx.Done()
		return nil, false, s.ctx.Err()
	}
	f, err := s.recvFrame()
	if err != nil {
		return nil, false, err
	}
	if f == nil {
		return nil, false, fmt.Errorf("expected relay frame")
	}
	switch x := f.Frame.(type) {
	case *pb.TunnelFrame_Data:
		if len(x.Data) > 0 && len(x.Data) <= 65536 {
			return x.Data, false, nil
		}
	case *pb.TunnelFrame_HalfClose:
		if x.HalfClose {
			if s.direct != nil {
				var extra [1]byte
				if n, err := io.ReadFull(s.direct.stream, extra[:]); n != 0 || err != io.EOF {
					return nil, false, fmt.Errorf("expected direct stream FIN")
				}
				s.readFIN = true
			}
			return nil, true, nil
		}
	}
	return nil, false, fmt.Errorf("invalid TCP relay frame")
}

// Conn adapts the admitted byte stream to net.Conn with independent EOFs.
func (s *Session) Conn() net.Conn {
	return s.tcpConn(s.negotiated)
}

func (s *Session) tcpConn(receipts bool) net.Conn {
	reader, toLocal := net.Pipe()
	writer, fromLocal := net.Pipe()
	conn := &tcpSessionConn{Conn: reader, writer: writer, done: make(chan struct{}), writeDone: make(chan struct{}), route: s.route(), receipt: &s.rawReceipt, waitReceipt: receipts}
	var once sync.Once
	conn.closeSession = func() {
		once.Do(func() {
			close(conn.done)
			_ = toLocal.Close()
			_ = fromLocal.Close()
			_ = s.Close()
		})
	}
	stop := context.AfterFunc(s.ctx, conn.closeSession)
	var sendingFIN atomic.Bool
	go func() {
		defer conn.closeSession()
		defer stop()
		for {
			b, half, err := s.Recv()
			if err != nil {
				if err == io.EOF && s.ctx.Err() == nil {
					conn.cleanEnd.Store(true)
				}
				return
			}
			if half {
				if receipts {
					_ = toLocal.Close()
					if err := s.rawTCPFIN(); err != nil {
						return
					}
					continue
				}
				peerFINFirst := !sendingFIN.Load()
				conn.peerFINFirst.Store(peerFINFirst)
				_ = toLocal.Close()
				if !peerFINFirst {
					// Drain all local writes, including the final frame, before
					// closing a request-first join.
					select {
					case <-conn.writeDone:
						if conn.writeErr == nil && s.ctx.Err() == nil {
							conn.cleanEnd.Store(true)
						}
					case <-s.ctx.Done():
					}
					return
				}
				// The device sent FIN first. Keep its join open for caller data.
				continue
			}
			if _, err = toLocal.Write(b); err != nil {
				return
			}
		}
	}()
	go func() {
		defer close(conn.writeDone)
		buf := make([]byte, 65536)
		for {
			n, err := fromLocal.Read(buf)
			if err == io.EOF {
				sendingFIN.Store(true)
				conn.writeErr = s.Send(nil, true)
				if conn.writeErr == nil && receipts {
					conn.writeErr = s.rawTCPFIN()
				}
				if conn.writeErr != nil {
					conn.closeSession()
				}
				return
			}
			if err == nil {
				err = s.Send(buf[:n], false)
			}
			if err != nil {
				conn.writeErr = err
				conn.closeSession()
				return
			}
			if observe := conn.onPayloadSent.Load(); observe != nil {
				(*observe)()
			}
		}
	}()
	return conn
}

// Separate pipes allow one direction to reach EOF without closing the other.
type tcpSessionConn struct {
	net.Conn
	writer        net.Conn
	closeSession  func()
	route         Route
	done          chan struct{}
	writeDone     chan struct{}
	writeErr      error
	onPayloadSent atomic.Pointer[func()]
	cleanEnd      atomic.Bool
	peerFINFirst  atomic.Bool
	receipt       *atomic.Bool
	waitReceipt   bool
}

func (c *tcpSessionConn) Write(p []byte) (int, error) { return c.writer.Write(p) }
func (c *tcpSessionConn) CloseWrite() error {
	_ = c.writer.Close()
	<-c.writeDone
	return c.writeErr
}
func (c *tcpSessionConn) Route() Route                 { return c.route }
func (c *tcpSessionConn) Done() <-chan struct{}        { return c.done }
func (c *tcpSessionConn) ObservePayloadSent(fn func()) { c.onPayloadSent.Store(&fn) }
func (c *tcpSessionConn) cleanReadEnd() bool {
	select {
	case <-c.done:
		return c.cleanEnd.Load() || c.waitReceipt && c.receipt.Load()
	default:
		return c.cleanEnd.Load()
	}
}

func (c *tcpSessionConn) waitForForwardEnd(ctx context.Context) {
	if c.waitReceipt || c.peerFINFirst.Load() {
		// In the reverse direction, closing the join would discard the final
		// frames still queued for the device. Let the join's lifetime end them.
		select {
		case <-ctx.Done():
		case <-c.done:
		}
	}
}
func (c *tcpSessionConn) SetWriteDeadline(t time.Time) error {
	return c.writer.SetWriteDeadline(t)
}
func (c *tcpSessionConn) SetDeadline(t time.Time) error {
	readErr := c.SetReadDeadline(t)
	writeErr := c.SetWriteDeadline(t)
	if readErr != nil {
		return readErr
	}
	return writeErr
}
func (c *tcpSessionConn) Close() error {
	c.closeSession()
	_ = c.writer.Close()
	return c.Conn.Close()
}
