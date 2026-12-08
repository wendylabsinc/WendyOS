package services

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/agent/udpmessage"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// One gRPC message is one complete datagram, including empty datagrams.
// The source endpoint retains its deployment guard and pending messages.
type lanUDPFlow struct {
	cc       *grpc.ClientConn
	stream   pb.WendyMeshService_MeshDialClient
	endpoint *udpmessage.Endpoint
	cancel   context.CancelFunc
	once     sync.Once
	replies  chan *udpmessage.Message
}

func openLANDatagrams(ctx context.Context, cc *grpc.ClientConn, port uint16, opts meshsession.UDPOptions) (mesh.UDPFlow, error) {
	if opts.Endpoint == nil {
		return nil, errors.New("missing source UDP endpoint")
	}
	owner, cancel, established := dialBoundContext(ctx)
	stream, err := pb.NewWendyMeshServiceClient(cc).MeshDial(owner, grpc.MaxCallRecvMsgSize(udpmessage.MaxMessageSize+64))
	if err != nil {
		cancel()
		return nil, err
	}
	err = stream.Send(&pb.MeshDialMessage{Content: &pb.MeshDialMessage_OpenUdp{OpenUdp: &pb.MeshDialOpen{Port: uint32(port)}}})
	if err != nil && !errors.Is(err, io.EOF) {
		cancel()
		return nil, err
	}
	ready, err := stream.Recv()
	if err != nil {
		cancel()
		return nil, err
	}
	if len(ready.Payload) != 0 || ready.HalfClose {
		cancel()
		return nil, errors.New("invalid UDP port acknowledgement")
	}
	established()
	if err := ctx.Err(); err != nil {
		cancel()
		return nil, err
	}
	f := &lanUDPFlow{cc: cc, stream: stream, endpoint: opts.Endpoint, cancel: cancel, replies: make(chan *udpmessage.Message)}
	if err := f.endpoint.ReserveSocketBytes(3 * (udpmessage.MaxMessageSize + 64)); err != nil {
		cancel()
		return nil, err
	}
	writes := make(chan []byte, 1)
	if err := f.endpoint.SetTransport(meshsession.MaxUDPTransportChunk, true, func(payload []byte) error {
		select {
		case <-owner.Done():
			return net.ErrClosed
		case writes <- payload:
			return nil
		default:
			return udpmessage.ErrQueueFull
		}
	}); err != nil {
		cancel()
		return nil, err
	}
	// A blocked gRPC write must still be interrupted by source retirement.
	go func() {
		select {
		case <-owner.Done():
		case <-opts.Done:
		case <-f.endpoint.Done():
		}
		_ = f.Close()
	}()
	go func() {
		defer f.Close()
		for {
			select {
			case <-owner.Done():
				return
			case b := <-writes:
				select {
				case <-f.endpoint.Done():
					return
				default:
				}
				frame := &pb.MeshDialData{Payload: b}
				if err := stream.Send(&pb.MeshDialMessage{Content: &pb.MeshDialMessage_Data{Data: frame}}); err != nil {
					return
				}
			}
		}
	}()
	go f.readReplies(owner)
	return f, nil
}

func (f *lanUDPFlow) readReplies(ctx context.Context) {
	defer f.Close()
	for {
		data, err := f.stream.Recv()
		if err != nil || data.HalfClose || len(data.Payload) > udpmessage.MaxMessageSize {
			return
		}
		msg, err := f.endpoint.RetainReceived(data.Payload)
		if errors.Is(err, udpmessage.ErrCapacity) {
			continue
		}
		if err != nil {
			return
		}
		select {
		case f.replies <- msg:
		case <-ctx.Done():
			msg.Release()
			return
		case <-f.endpoint.Done():
			msg.Release()
			return
		}
	}
}

func (f *lanUDPFlow) Send(b []byte) error { return f.endpoint.Send(b) }
func (f *lanUDPFlow) Receive(ctx context.Context) (*udpmessage.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.endpoint.Done():
		return nil, net.ErrClosed
	case m := <-f.replies:
		return m, nil
	}
}

func (f *lanUDPFlow) Close() error {
	f.once.Do(func() {
		f.cancel()
		_ = f.cc.Close()
		f.endpoint.Close()
	})
	return nil
}

func (s *MeshService) SetUDPIngress(auth meshsession.UDPAuthorizer, messages *udpmessage.Manager) {
	s.udpIngress, s.udpMessages = auth, messages
}

func (s *MeshService) serveLANDatagrams(stream pb.WendyMeshService_MeshDialServer, number uint32) error {
	peer, err := s.deviceIdentityFromContext(stream.Context())
	if err != nil {
		return err
	}
	if number == 0 || number > 65535 {
		return status.Error(codes.InvalidArgument, "invalid published UDP port")
	}
	if s.udpIngress == nil || s.udpMessages == nil {
		return status.Error(codes.PermissionDenied, "UDP app ingress unavailable")
	}
	port := uint16(number)
	token := s.udpIngress.UDPToken(port)
	endpoint, err := s.udpMessages.Open(peer, func(send func() error) error {
		return s.udpIngress.WithAuthorizedUDPToken(port, token, func(netip.AddrPort) error { return send() })
	})
	if err != nil {
		return status.Error(codes.ResourceExhausted, "UDP application capacity is busy")
	}
	defer endpoint.Close()
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	flow, err := meshsession.DialLocalUDP(ctx, s.udpIngress, port, meshsession.UDPOptions{Endpoint: endpoint, Done: ctx.Done()})
	if err != nil {
		if errors.Is(err, meshingress.ErrPortDenied) || errors.Is(err, meshsession.ErrDenied) {
			return status.Error(codes.PermissionDenied, "UDP port is not published by a running app")
		}
		return status.Error(codes.Unavailable, "could not open published UDP port")
	}
	defer flow.Close()
	if err := stream.Send(&pb.MeshDialData{}); err != nil {
		return err
	}
	s.logger.Info("direct LAN UDP app flow admitted", zap.String("caller_principal", peer.Principal()), zap.Uint16("port", port))
	done := make(chan error, 2)
	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				done <- err
				return
			}
			data := msg.GetData()
			if data == nil || data.HalfClose || len(data.Payload) > udpmessage.MaxMessageSize {
				done <- status.Error(codes.InvalidArgument, "invalid UDP datagram")
				return
			}
			if err := flow.Send(data.Payload); err != nil {
				done <- err
				return
			}
			touch()
		}
	}()
	go func() {
		for {
			msg, err := flow.Receive(ctx)
			if err != nil {
				done <- err
				return
			}
			err = stream.Send(&pb.MeshDialData{Payload: msg.Payload})
			msg.Release()
			if err != nil {
				done <- err
				return
			}
			touch()
		}
	}()
	idle := time.NewTimer(30 * time.Second)
	defer idle.Stop()
	for {
		select {
		case err := <-done:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-endpoint.Done():
			return net.ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		case <-idle.C:
			return nil
		case <-activity:
			idle.Reset(30 * time.Second)
		}
	}
}
