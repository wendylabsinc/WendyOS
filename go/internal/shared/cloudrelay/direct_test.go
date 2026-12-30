//go:build !js && !wasip1

package cloudrelay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestDirectSTUNResponses(t *testing.T) {
	// IPv4 and IPv6 success responses from the service-protos conformance fixture.
	password, _ := hex.DecodeString("404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f")
	transaction, _ := hex.DecodeString("000102030405060708090a0b")
	for i, wire := range []string{
		"010100302112a442000102030405060708090a0b0020000800018af3e721c056001c002050018da81760e1bb1e5a98f8c8597d3a478a0ece247aa4ba16d178cd073be200",
		"0101003c2112a442000102030405060708090a0b0020001400028af30113a9fa0001020304050607090b090f001c00205b49036081b70430e374e1cc25a00f96fc82e9a212c15d64dfec400dd0b0d1b7",
	} {
		reply, err := hex.DecodeString(wire)
		if err != nil || !validSTUNReply(reply, transaction, password, i == 1) {
			t.Fatalf("rejected STUN fixture %d", i)
		}
		reply[len(reply)-1] ^= 1
		if validSTUNReply(reply, transaction, password, i == 1) {
			t.Fatalf("accepted modified STUN fixture %d", i)
		}
	}
}

func TestDirectPendingExpiryReportsSetupFailure(t *testing.T) {
	session := &Session{ctx: t.Context()}
	join := &directTestJoin{status: make(chan *pb.DirectSetupStatus, 1)}
	session.stream = join
	attempt := &directAttempt{start: &pb.DirectSetupStart{AttemptId: []byte("16-byte-attempt!")}}
	expiry, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	decision := make(chan directResponse, 1)
	go func() {
		status := <-join.status
		if !status.GetFailed() || !bytes.Equal(status.GetAttemptId(), attempt.start.AttemptId) {
			decision <- directResponse{err: io.ErrUnexpectedEOF}
			return
		}
		decision <- directResponse{msg: &pb.JoinSessionResponse{Message: &pb.JoinSessionResponse_DirectRoute{
			DirectRoute: &pb.DirectRouteSelection{AttemptId: attempt.start.AttemptId, Route: pb.DirectRoute_DIRECT_ROUTE_RELAY},
		}}}
	}()
	msg, err := session.awaitDirectResponse(attempt, expiry, decision, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := attempt.validateRoute(msg.GetDirectRoute(), false); err != nil {
		t.Fatal(err)
	}
}

func TestDirectQUICFrames(t *testing.T) {
	sessions := func(t *testing.T) (callerSession *Session, agentSession *Session, path *directPath) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		keys := make([]*ecdsa.PrivateKey, 2)
		sockets := make([]*net.UDPConn, 2)
		for i := range keys {
			var err error
			keys[i], err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			sockets[i], err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sockets[i].Close() })
		}
		c := claims{
			Aud: "test-broker", Session: "test-session", RelayExp: time.Now().Add(time.Minute).Unix(),
			Caller: binding(publicDER(keys[0])), Agent: binding(publicDER(keys[1])),
		}
		base := directAttempt{start: &pb.DirectSetupStart{AttemptId: []byte("16-byte-attempt!")}, claims: c, grantHash: digest([]byte("test-grant"))}
		caller, agent := base, base
		caller.role, caller.signing = "caller", keys[0]
		agent.role, agent.signing = "agent", keys[1]
		type result struct {
			path    *directPath
			binding []byte
		}
		agentReady := make(chan result, 1)
		go func() {
			path, binding := agent.openQUIC(ctx, sockets[1], sockets[0].LocalAddr().(*net.UDPAddr).AddrPort())
			agentReady <- result{path, binding}
		}()
		callerPath, callerBinding := caller.openQUIC(ctx, sockets[0], sockets[1].LocalAddr().(*net.UDPAddr).AddrPort())
		agentResult := <-agentReady
		if callerPath != nil {
			t.Cleanup(callerPath.close)
		}
		if agentResult.path != nil {
			t.Cleanup(agentResult.path.close)
		}
		if callerPath == nil || agentResult.path == nil || len(callerBinding) != 32 || !bytes.Equal(callerBinding, agentResult.binding) {
			t.Fatal("peers did not prove readiness for the same QUIC connection")
		}
		return &Session{ctx: ctx, direct: &directFrames{stream: callerPath.stream}},
			&Session{ctx: ctx, direct: &directFrames{stream: agentResult.path.stream}}, callerPath
	}

	t.Run("stream", func(t *testing.T) {
		caller, agent, _ := sessions(t)
		payload := bytes.Repeat([]byte{0xab}, 65536)
		if err := caller.Send(payload, true); err != nil {
			t.Fatal(err)
		}
		if data, half, err := agent.Recv(); !bytes.Equal(data, payload) || half || err != nil {
			t.Fatalf("stream payload length %d, half=%t, err=%v", len(data), half, err)
		}
		if _, half, err := agent.Recv(); !half || err != nil {
			t.Fatalf("half-close: half=%t, err=%v", half, err)
		}
		if err := agent.Send([]byte("response after FIN"), false); err != nil {
			t.Fatal(err)
		}
		if data, _, err := caller.Recv(); string(data) != "response after FIN" || err != nil {
			t.Fatalf("response after FIN: %q, %v", data, err)
		}
	})
	t.Run("device half-closes before caller sends", func(t *testing.T) {
		caller, agent, path := sessions(t)
		joined := make(chan struct{})
		defer func() {
			select {
			case <-joined:
			default:
				close(joined)
			}
		}()
		receipt := make(chan struct{})
		attachDirectTestJoin(t, caller, path, time.Now().Add(time.Minute), joined)
		caller.negotiated = true
		caller.stream.(*directTestJoin).receipt = receipt
		conn := caller.Conn().(*tcpSessionConn)
		defer conn.Close()
		if err := agent.Send([]byte("device first"), true); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(conn); err != nil || string(got) != "device first" {
			t.Fatalf("caller read %q, %v", got, err)
		}
		if _, err := io.WriteString(conn, "caller after FIN"); err != nil {
			t.Fatal(err)
		}
		if err := conn.CloseWrite(); err != nil {
			t.Fatal(err)
		}
		if data, half, err := agent.Recv(); string(data) != "caller after FIN" || half || err != nil {
			t.Fatalf("agent read %q, half=%t, err=%v", data, half, err)
		}
		if _, half, err := agent.Recv(); !half || err != nil {
			t.Fatalf("agent half-close: half=%t, err=%v", half, err)
		}
		awaitRelayPhase(t, receipt, "direct caller did not acknowledge both FINs")
		select {
		case <-conn.Done():
			t.Fatal("direct caller closed before the broker ended the join")
		default:
		}
		close(joined)
		awaitRelayPhase(t, conn.Done(), "direct caller did not end after broker EOF")
	})
	t.Run("datagram", func(t *testing.T) {
		caller, agent, _ := sessions(t)
		send, recv := &DatagramSession{session: caller}, &DatagramSession{session: agent}
		for i, payload := range [][]byte{nil, bytes.Repeat([]byte{0xcd}, maxDatagramPayload)} {
			flow := ^uint32(i)
			if err := send.Send(flow, payload); err != nil {
				t.Fatal(err)
			}
			msg, err := recv.Recv()
			if err != nil || msg.GetFlowId() != flow || msg.GetDestinationId() != 1 || !bytes.Equal(msg.GetPayload(), payload) {
				t.Fatalf("datagram length %d changed, err=%v", len(payload), err)
			}
		}
		if err := send.Send(1, make([]byte, maxDatagramPayload+1)); err == nil {
			t.Fatal("oversized datagram was accepted")
		}
		if err := caller.direct.stream.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := recv.Recv(); err != io.ErrUnexpectedEOF {
			t.Fatalf("unexpected FIN read as %v", err)
		}
	})
	t.Run("join closed", func(t *testing.T) {
		caller, peer, path := sessions(t)
		ended := make(chan struct{})
		attachDirectTestJoin(t, caller, path, time.Now().Add(time.Minute), ended)
		close(ended)
		select {
		case <-caller.ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("direct session remained active after broker join closed")
		}
		read := make(chan error, 1)
		go func() { _, _, err := peer.Recv(); read <- err }()
		select {
		case err := <-read:
			if err == nil {
				t.Fatal("peer received an application frame after join closed")
			}
		case <-time.After(time.Second):
			t.Fatal("QUIC path remained open after broker join closed")
		}
	})
	t.Run("signed expiry while join is open", func(t *testing.T) {
		caller, peer, path := sessions(t)
		expires := time.Now().Add(150 * time.Millisecond)
		ended := make(chan struct{})
		defer close(ended)
		attachDirectTestJoin(t, caller, path, expires, ended)
		if deadline, _ := caller.ctx.Deadline(); !deadline.Equal(expires) {
			t.Fatalf("direct deadline %s differs from signed expiry %s", deadline, expires)
		}
		select {
		case <-caller.ctx.Done():
			if caller.ctx.Err() != context.DeadlineExceeded {
				t.Fatal(caller.ctx.Err())
			}
		case <-time.After(time.Second):
			t.Fatal("direct session outlived signed expiry")
		}
		if err := caller.Send([]byte("expired"), false); err != context.DeadlineExceeded {
			t.Fatalf("send after signed expiry returned %v", err)
		}
		read := make(chan error, 1)
		go func() { _, _, err := peer.Recv(); read <- err }()
		select {
		case err := <-read:
			if err == nil {
				t.Fatal("peer received payload after signed expiry")
			}
		case <-time.After(time.Second):
			t.Fatal("QUIC path remained open after signed expiry")
		}
	})
}

func attachDirectTestJoin(t *testing.T, s *Session, path *directPath, expires time.Time, ended <-chan struct{}) {
	t.Helper()
	s.ctx, s.cancel = context.WithCancel(s.ctx)
	t.Cleanup(s.cancel)
	conn, err := grpc.NewClient("passthrough:///unused", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	s.conn, s.stream = conn, &directTestJoin{ended: ended}
	s.useDirect(path, expires, false)
}

type directTestJoin struct {
	pb.TunnelBrokerV2Service_JoinSessionClient
	ended   <-chan struct{}
	status  chan *pb.DirectSetupStatus
	receipt chan struct{}
}

func (s *directTestJoin) CloseSend() error {
	close(s.receipt)
	return nil
}

func (s *directTestJoin) Recv() (*pb.JoinSessionResponse, error) {
	<-s.ended
	return nil, io.EOF
}

func (s *directTestJoin) Send(msg *pb.JoinSessionRequest) error {
	s.status <- msg.GetDirectStatus()
	return nil
}
