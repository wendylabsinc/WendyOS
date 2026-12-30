package cloudrelay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type forwardingTestJoin struct {
	pb.TunnelBrokerV2Service_JoinSessionClient
	ctx       context.Context
	send      func(*pb.JoinSessionRequest) error
	responses <-chan *pb.JoinSessionResponse
}

func (s *forwardingTestJoin) Recv() (*pb.JoinSessionResponse, error) {
	select {
	case msg := <-s.responses:
		return msg, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *forwardingTestJoin) Send(msg *pb.JoinSessionRequest) error { return s.send(msg) }

func TestSessionConnWaitsForFinalSendBeforeTeardown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	grpcConn, err := grpc.NewClient("passthrough:///unused", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	sendingFIN, releaseFIN := make(chan struct{}), make(chan struct{})
	responses := make(chan *pb.JoinSessionResponse, 1)
	stream := &forwardingTestJoin{ctx: ctx, responses: responses, send: func(msg *pb.JoinSessionRequest) error {
		if !msg.GetFrame().GetHalfClose() {
			return errors.New("expected TCP FIN")
		}
		close(sendingFIN)
		select {
		case <-releaseFIN:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	s := &Session{ctx: ctx, cancel: cancel, conn: grpcConn, stream: stream}
	conn := s.Conn().(*tcpSessionConn)
	t.Cleanup(func() { _ = conn.Close() })
	sent := make(chan error, 1)
	go func() { sent <- conn.CloseWrite() }()
	awaitRelayPhase(t, sendingFIN, "caller did not start its FIN send")
	responses <- &pb.JoinSessionResponse{Message: &pb.JoinSessionResponse_Frame{Frame: &pb.TunnelFrame{
		Frame: &pb.TunnelFrame_HalfClose{HalfClose: true},
	}}}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("caller received %v, want EOF", err)
	}
	select {
	case <-conn.Done():
		t.Fatal("join closed with the final send still pending")
	default:
	}
	close(releaseFIN)
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	awaitRelayPhase(t, conn.Done(), "join still open after both FINs")
}

func TestSessionConnFirstSendFailureDoesNotReportPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	grpcConn, err := grpc.NewClient("passthrough:///unused", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	sending := make(chan struct{})
	fail := make(chan struct{})
	stream := &forwardingTestJoin{ctx: ctx, send: func(msg *pb.JoinSessionRequest) error {
		if string(msg.GetFrame().GetData()) != "payload" {
			t.Errorf("unexpected frame %v", msg)
		}
		close(sending)
		<-fail
		return errors.New("send failed")
	}}
	s := &Session{ctx: ctx, cancel: cancel, conn: grpcConn, stream: stream}
	conn := s.Conn().(*tcpSessionConn)
	t.Cleanup(func() { _ = conn.Close() })
	reported := make(chan struct{}, 1)
	conn.ObservePayloadSent(func() { reported <- struct{}{} })
	if _, err := io.WriteString(conn, "payload"); err != nil {
		t.Fatal(err)
	}
	<-sending
	close(fail)
	<-conn.writeDone
	select {
	case <-reported:
		t.Fatal("pipe acceptance was reported as payload transfer")
	default:
	}
	if conn.writeErr == nil {
		t.Fatal("expected send failure")
	}
}

func TestSessionConnHalfClosesInBothDirections(t *testing.T) {
	testForwardHalfCloses(t, false)
}

func TestMuxHalfClosesInBothDirections(t *testing.T) {
	testForwardHalfCloses(t, true)
}

func testForwardHalfCloses(t *testing.T, multiplexed bool) {
	serverTLS, clientTLS := forwardTestTLS(t)
	for _, inboundFirst := range []bool{false, true} {
		name := "request first"
		if inboundFirst {
			name = "response first"
		}
		t.Run(name, func(t *testing.T) {
			received := make(chan struct{})
			check := &relayLifecycle{
				configure:    func(_ *testRelay, _ *Agent) {},
				tcpHalfClose: true,
				tcpService: func(device net.Conn) {
					_ = device.SetDeadline(time.Now().Add(3 * time.Second))
					reply := func() {
						if _, err := io.WriteString(device, "response"); err != nil {
							t.Error(err)
						}
						if err := device.(*net.TCPConn).CloseWrite(); err != nil {
							t.Error(err)
						}
					}
					if inboundFirst {
						reply()
					}
					if got, err := io.ReadAll(device); err != nil || string(got) != "request" {
						t.Errorf("device read %q, %v", got, err)
					}
					close(received)
					if !inboundFirst {
						reply()
					}
				},
				tcpExercise: func(conn net.Conn, _ *Agent) {
					_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
					sent := make(chan struct{}, 1)
					conn.(interface{ ObservePayloadSent(func()) }).ObservePayloadSent(func() { sent <- struct{}{} })
					read := func() {
						if got, err := io.ReadAll(conn); err != nil || string(got) != "response" {
							t.Fatalf("caller read %q, %v", got, err)
						}
					}
					if inboundFirst {
						read()
						select {
						case <-sent:
							t.Fatal("reported upload before sending the request")
						default:
						}
					}
					if _, err := io.WriteString(conn, "request"); err != nil {
						t.Fatal(err)
					}
					if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
						t.Fatal(err)
					}
					if !inboundFirst {
						read()
					}
					select {
					case <-received:
					case <-time.After(time.Second):
						t.Fatal("device did not receive the request")
					}
					select {
					case <-sent:
					case <-time.After(time.Second):
						t.Fatal("successful upload was not reported")
					}
				},
			}
			if multiplexed {
				check.configure = func(_ *testRelay, agent *Agent) {
					agent.ForwardTLS = func() (*tls.Config, error) { return serverTLS, nil }
					agent.MTLSPort = 0
				}
				check.tcpOpen = func(ctx, auth context.Context, cloud *grpc.ClientConn, verifier *Verifier, asset, service string, sign func([]byte) ([]byte, error)) (net.Conn, error) {
					conn, expires, err := OpenTCPMux(ctx, auth, cloud, verifier, asset, service, sign)
					if err != nil {
						return nil, err
					}
					mux, err := NewMuxClient(tls.Client(conn, clientTLS), expires, RouteOf(conn))
					if err != nil {
						return nil, err
					}
					t.Cleanup(func() { _ = mux.Close() })
					return mux.Dial(ctx)
				}
			}
			testAuthorizedRelay(t, "tcp", false, check)
		})
	}
}
