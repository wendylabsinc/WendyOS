package meshpeer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

const (
	getGraph         uint16 = 2
	watchGraph       uint16 = 3
	getDirectLinks   uint16 = 4
	watchDirectLinks uint16 = 5
)

// A Lite entry forwards the viewer projection without staging a whole graph
// or interpreting the collector's private connection dictionary.
func (s LiteServer) serveGraph(ctx context.Context, peer meshid.Device, conn net.Conn, watch bool) {
	var req pb.CollectorRequest
	if s.Graph == nil || readProto(conn, &req, meshsession.MaxRoleRequest) != nil || req.ExpectedRun == 0 || !req.IncludeDirectory {
		return
	}
	if !watch {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, meshsession.TLSAppSessionSetupTimeout)
		defer stop()
	}
	// One request per channel. EOF or any unexpected client bytes retire
	// demand even while the topology stays quiet. Unblock and join the reader
	// before returning the channel to its owner.
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		_, _ = conn.Read(b[:])
		cancel()
	}()
	defer func() { _ = conn.SetReadDeadline(time.Now()); <-done }()
	tenant := peer.Tenant().UUID()
	started := false
	_ = s.Graph(call, peer, &req, watch, func(f *pb.TopologyFrame) error {
		if err := call.Err(); err != nil {
			return err
		}
		if f == nil || f.Define != nil || (started && !watch) {
			return errors.New("unexpected frame for Lite viewer")
		}
		if !started {
			if (f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE && !(watch && f.Snapshot == pb.TopologyFrame_SNAPSHOT_BEGIN)) || !bytes.Equal(f.GetDirectory().GetTenantUuid(), tenant[:]) {
				return errors.New("expected an initial topology for the caller's tenant")
			}
			started = true
		}
		return writeProto(conn, f)
	})
}

// GetLiteDirectLinks uses the application TLS service even when a Lite
// management client already occupies its sole native WendyCom slot.
func GetLiteDirectLinks(ctx context.Context, node *localmesh.Node, target meshid.Device, req *pb.ReporterRequest) (*pb.TopologyFrame, error) {
	if req.GetCollectorRun() == 0 {
		return nil, errors.New("missing topology collector run")
	}
	request, err := proto.Marshal(req)
	if err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, meshsession.TLSAppSessionSetupTimeout)
	defer cancel()
	f := new(pb.TopologyFrame)
	err = meshsession.WithLiteRoleRPC(call, node, target, getDirectLinks, request, func(conn net.Conn) error {
		if err := readProto(conn, f, maxRoleReply); err != nil {
			return err
		}
		if f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE || f.Directory != nil {
			return errors.New("expected a direct link snapshot")
		}
		return call.Err()
	})
	if err != nil {
		return nil, err
	}
	return f, nil
}

// WatchLiteDirectLinks binds one ordered stream to the current reporter.
// Closing the TLS connection cancels the remote subscription. There is no
// watch traffic between changes and no idle timeout after the first reply.
func WatchLiteDirectLinks(ctx context.Context, node *localmesh.Node, target meshid.Device, req *pb.ReporterRequest, send func(*pb.TopologyFrame) error) error {
	if req.GetCollectorRun() == 0 || send == nil {
		return errors.New("invalid topology watch")
	}
	request, err := proto.Marshal(req)
	if err != nil {
		return err
	}
	return meshsession.WithLiteRoleRPC(ctx, node, target, watchDirectLinks, request, func(conn net.Conn) error {
		return readLiteDirect(ctx, conn, send)
	})
}

func readLiteDirect(ctx context.Context, conn net.Conn, send func(*pb.TopologyFrame) error) error {
	const frameTimeout = 30 * time.Second
	if err := conn.SetReadDeadline(time.Now().Add(frameTimeout)); err != nil {
		return err
	}
	first, idle := true, false
	for {
		// A quiet watch can wait indefinitely. Once the first length
		// byte arrives, bound the whole update (including all chunks)
		// so a stalled stream cannot preserve a stale report forever.
		var header [2]byte
		n, err := io.ReadAtLeast(conn, header[:], 1)
		if err != nil {
			return err
		}
		if idle {
			if err := conn.SetReadDeadline(time.Now().Add(frameTimeout)); err != nil {
				return err
			}
		}
		if _, err := io.ReadFull(conn, header[n:]); err != nil {
			return err
		}
		f := new(pb.TopologyFrame)
		if err := readProtoBody(conn, header, f, maxRoleReply); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.Directory != nil || proto.Size(f) == 0 {
			return errors.New("invalid direct link frame")
		}
		if first {
			if f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE && f.Snapshot != pb.TopologyFrame_SNAPSHOT_BEGIN {
				return errors.New("missing initial direct link snapshot")
			}
			first = false
		}
		if err := send(f); err != nil {
			return err
		}
		idle = f.Snapshot != pb.TopologyFrame_SNAPSHOT_BEGIN && f.Snapshot != pb.TopologyFrame_SNAPSHOT_CONTINUE
		if idle {
			// A pipe can close between the last payload and this reset.
			// Let the next Read distinguish peer EOF from a local close.
			if err := conn.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				return err
			}
		}
	}
}
