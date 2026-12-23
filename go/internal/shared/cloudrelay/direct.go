package cloudrelay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/relaypb"
	"google.golang.org/protobuf/proto"
)

const directSupported = runtime.GOOS != "js" && runtime.GOOS != "wasip1"

type directAttempt struct {
	start              *pb.DirectSetupStart
	claims             claims
	role               string
	signing, agreement *ecdsa.PrivateKey
	grantHash          []byte
}

type directResponse struct {
	msg *pb.JoinSessionResponse
	err error
}

func (s *Session) selectRoute(a *directAttempt) error {
	if len(a.start.AttemptId) != 16 {
		return fmt.Errorf("invalid Cloud direct attempt")
	}
	timer := time.AfterFunc(4*time.Second, s.cancel)
	defer timer.Stop()
	expires := time.Unix(a.claims.RelayExp, 0)
	expiry, cancelExpiry := context.WithDeadline(s.ctx, expires)
	defer cancelExpiry()
	if expiry.Err() != nil {
		return s.failDirect(a, true)
	}
	ctx, cancel := context.WithTimeout(expiry, 3*time.Second)
	defer cancel()

	stun, err := directEndpoint(a.start.StunServer)
	var socket *net.UDPConn
	if err == nil {
		network := "udp4"
		if stun.Addr().Is6() {
			network = "udp6"
		}
		socket, err = net.ListenUDP(network, nil)
	}
	if err != nil {
		return s.failDirect(a, true)
	}
	stopExpiry := context.AfterFunc(expiry, func() { _ = socket.Close() })
	defer stopExpiry()
	keepSocket := false
	defer func() {
		if !keepSocket {
			_ = socket.Close()
		}
	}()

	stopProbe, err := startSTUNProbe(ctx, socket, stun, a.start)
	if err != nil {
		return s.failDirect(a, true)
	}
	first, err := s.awaitDirectResponse(a, expiry, s.recvDirectResponse(), true)
	stopProbe()
	if err != nil {
		return fmt.Errorf("awaiting Cloud direct setup: %w", err)
	}
	if route := first.GetDirectRoute(); route != nil {
		return a.validateRoute(route, false)
	}
	envelope := first.GetDirectPeer()
	if envelope == nil {
		return fmt.Errorf("expected Cloud direct setup response")
	}
	if expiry.Err() != nil {
		return s.failDirect(a, false)
	}
	peer, err := a.peerEndpoint(envelope, stun.Addr().BitLen())
	if err != nil {
		return s.failDirect(a, false)
	}

	type setupResult struct {
		path    *directPath
		binding []byte
	}
	setup := make(chan setupResult, 1)
	decision := s.recvDirectResponse()
	go func() {
		path, binding := a.openQUIC(ctx, socket, peer)
		setup <- setupResult{path, binding}
	}()
	var result setupResult
	var selected directResponse
	select {
	case result = <-setup:
		if result.path != nil {
			defer func() {
				if !keepSocket {
					result.path.close()
				}
			}()
		}
		if expiry.Err() != nil {
			result.binding = nil
		}
		if err := s.sendDirectStatus(a, result.binding); err != nil {
			return err
		}
		if len(result.binding) == 0 {
			selected = <-decision
		} else {
			selected.msg, selected.err = s.awaitDirectResponse(a, expiry, decision, false)
		}
	case selected = <-decision:
		cancel()
		if result = <-setup; result.path != nil {
			result.path.close()
		}
		if selected.err != nil {
			return selected.err
		}
		return a.validateRoute(selected.msg.GetDirectRoute(), false)
	}
	if selected.err != nil {
		return selected.err
	}
	route := selected.msg.GetDirectRoute()
	if err := a.validateRoute(route, len(result.binding) != 0); err != nil {
		return err
	}
	if route.Route == pb.DirectRoute_DIRECT_ROUTE_RELAY {
		return nil
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(expires) {
		return context.DeadlineExceeded
	}

	keepSocket = true
	s.useDirect(result.path, expires, a.role == "agent")
	return nil
}

func (s *Session) recvDirectResponse() <-chan directResponse {
	received := make(chan directResponse, 1)
	go func() {
		msg, err := s.stream.Recv()
		received <- directResponse{msg, err}
	}()
	return received
}

func (s *Session) awaitDirectResponse(a *directAttempt, expiry context.Context, received <-chan directResponse, awaitingEnvelope bool) (*pb.JoinSessionResponse, error) {
	select {
	case result := <-received:
		return result.msg, result.err
	case <-expiry.Done():
		if err := s.ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.sendDirectStatus(a, nil); err != nil {
			return nil, err
		}
		result := <-received
		if peer := result.msg.GetDirectPeer(); awaitingEnvelope && peer != nil && bytes.Equal(peer.AttemptId, a.start.AttemptId) {
			return s.stream.Recv()
		}
		return result.msg, result.err
	}
}

func (s *Session) useDirect(path *directPath, expires time.Time, agent bool) {
	// The QUIC path ends at the signed expiry even if the join is still open.
	ctx, cancel := context.WithDeadline(s.ctx, expires)
	joinCancel := s.cancel
	s.ctx = ctx
	s.cancel = func() {
		cancel()
		joinCancel()
	}
	_ = path.stream.SetDeadline(expires)
	s.direct = &directFrames{stream: path.stream}
	context.AfterFunc(ctx, func() {
		_ = s.Close()
		path.close()
	})
	context.AfterFunc(path.connection.Context(), func() { _ = s.Close() })
	// The join stays open for revocation, peer disconnect and expiry.
	go func() {
		_, _ = s.stream.Recv()
		_ = s.Close()
	}()
	if agent {
		go func() {
			if _, err := path.connection.AcceptStream(ctx); err == nil {
				_ = s.Close()
			}
		}()
	}
}

func (a *directAttempt) validateRoute(route *pb.DirectRouteSelection, ready bool) error {
	if route == nil || !bytes.Equal(route.AttemptId, a.start.AttemptId) {
		return fmt.Errorf("invalid Cloud direct route decision")
	}
	if route.Route != pb.DirectRoute_DIRECT_ROUTE_RELAY && (route.Route != pb.DirectRoute_DIRECT_ROUTE_QUIC || !ready) {
		return fmt.Errorf("unexpected Cloud direct route")
	}
	return nil
}

func (s *Session) failDirect(a *directAttempt, awaitingEnvelope bool) error {
	if err := s.sendDirectStatus(a, nil); err != nil {
		return err
	}
	msg, err := s.stream.Recv()
	if err != nil {
		return err
	}
	// The envelope can already be in flight when an endpoint's probe fails.
	if peer := msg.GetDirectPeer(); awaitingEnvelope && peer != nil && bytes.Equal(peer.AttemptId, a.start.AttemptId) {
		msg, err = s.stream.Recv()
		if err != nil {
			return err
		}
	}
	return a.validateRoute(msg.GetDirectRoute(), false)
}

func (s *Session) sendDirectStatus(a *directAttempt, binding []byte) error {
	status := &pb.DirectSetupStatus{AttemptId: a.start.AttemptId, Result: &pb.DirectSetupStatus_Failed{Failed: true}}
	if len(binding) != 0 {
		status.Result = &pb.DirectSetupStatus_QuicBinding{QuicBinding: binding}
	}
	if err := s.stream.Send(&pb.JoinSessionRequest{Message: &pb.JoinSessionRequest_DirectStatus{DirectStatus: status}}); err != nil {
		// A terminal response or status can already be queued when Send reports EOF.
		if err != io.EOF {
			return err
		}
	}
	return nil
}

func directEndpoint(endpoint *pb.DirectUdpEndpoint) (netip.AddrPort, error) {
	ip, ok := netip.AddrFromSlice(endpoint.GetIp())
	port := endpoint.GetPort()
	if !ok || ip.Is4In6() || !ip.IsGlobalUnicast() || ip.IsPrivate() || directNonPublic(ip) || port == 0 || port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("invalid direct tunnel endpoint")
	}
	return netip.AddrPortFrom(ip, uint16(port)), nil
}

var directNonPublicRanges = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"), netip.MustParsePrefix("fec0::/10"),
}

func directNonPublic(ip netip.Addr) bool {
	for _, prefix := range directNonPublicRanges {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (a *directAttempt) peerEndpoint(e *pb.DirectPeerEnvelope, bits int) (netip.AddrPort, error) {
	if !bytes.Equal(e.AttemptId, a.start.AttemptId) || e.Suite != pb.HpkeSuite_HPKE_SUITE_DHKEM_P256_HKDF_SHA256_HKDF_SHA256_AES_128_GCM ||
		len(e.EncapsulatedKey) != 65 || len(e.Ciphertext) < 36 || len(e.Ciphertext) > 64 {
		return netip.AddrPort{}, fmt.Errorf("invalid direct peer envelope")
	}
	info := canonical([]byte("wendycloud.tunnel.v2/direct-peer-info/1"), []byte(a.claims.Aud), []byte(a.claims.Session), e.AttemptId, []byte(a.role), digest(publicDER(a.agreement)))
	aad := canonical([]byte("wendycloud.tunnel.v2/direct-peer-aad/1"), a.grantHash, e.AttemptId, []byte(a.role))
	plaintext, err := openTunnelEnvelope(a.agreement, info, aad, e.EncapsulatedKey, e.Ciphertext)
	if err != nil {
		return netip.AddrPort{}, err
	}
	var endpoints pb.DirectPeerEndpoints
	if err := proto.Unmarshal(plaintext, &endpoints); err != nil {
		return netip.AddrPort{}, err
	}
	if len(endpoints.ProtoReflect().GetUnknown()) != 0 || len(endpoints.GetCaller().ProtoReflect().GetUnknown()) != 0 || len(endpoints.GetAgent().ProtoReflect().GetUnknown()) != 0 {
		return netip.AddrPort{}, fmt.Errorf("unexpected fields in direct peer endpoints")
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(&endpoints)
	if err != nil || !bytes.Equal(encoded, plaintext) {
		return netip.AddrPort{}, fmt.Errorf("noncanonical direct peer endpoints")
	}
	caller, callerErr := directEndpoint(endpoints.Caller)
	agent, agentErr := directEndpoint(endpoints.Agent)
	if callerErr != nil || agentErr != nil || caller.Addr().BitLen() != bits || agent.Addr().BitLen() != bits {
		return netip.AddrPort{}, fmt.Errorf("invalid direct peer addresses")
	}
	if a.role == "caller" {
		return agent, nil
	}
	return caller, nil
}
