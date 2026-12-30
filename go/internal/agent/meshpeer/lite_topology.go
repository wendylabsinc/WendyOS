package meshpeer

import (
	"bytes"
	"context"
	"errors"
	"net"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

const (
	getGraph       uint16 = 2
	getDirectLinks uint16 = 4
)

// A Lite entry forwards the viewer projection without staging a whole graph
// or interpreting the collector's private connection dictionary.
func (s LiteServer) serveGraph(ctx context.Context, peer meshid.Device, conn net.Conn) {
	var req pb.CollectorRequest
	if s.Graph == nil || readProto(conn, &req, meshsession.MaxRoleRequest) != nil || req.ExpectedRun == 0 || !req.IncludeDirectory {
		return
	}
	call, cancel := context.WithTimeout(ctx, meshsession.TLSAppSessionSetupTimeout)
	defer cancel()
	tenant := peer.Tenant().UUID()
	sent := false
	_ = s.Graph(call, peer, &req, false, func(f *pb.TopologyFrame) error {
		if err := call.Err(); err != nil {
			return err
		}
		if sent || f.GetSnapshot() != pb.TopologyFrame_SNAPSHOT_COMPLETE || !bytes.Equal(f.GetDirectory().GetTenantUuid(), tenant[:]) {
			return errors.New("expected a complete topology for the caller's tenant")
		}
		sent = true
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
