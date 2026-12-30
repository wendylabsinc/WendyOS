// Package meshpeer carries typed mesh RPCs on constrained-device sessions.
package meshpeer

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	roles "github.com/wendylabsinc/wendy/go/proto/gen/meshrolespb/v1"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

const (
	confirmRole  uint16 = 1
	maxRoleReply        = 4096
)

// LiteServer is installed on the mesh-only app TLS listener. The session
// validates the device principal and installed route, then calls Serve.
type LiteServer struct {
	Graph   func(context.Context, meshid.Device, *pb.CollectorRequest, bool, func(*pb.TopologyFrame) error) error
	Confirm func(context.Context, meshid.Device, *roles.ConfirmRoleRequest) (*roles.ConfirmRoleResponse, error)
}

// Serve accepts one typed request. Refusals close the channel without a
// reply. A negative confirmation is a successful zero-length protobuf.
func (s LiteServer) Serve(ctx context.Context, peer meshid.Device, method uint16, conn net.Conn) {
	if ctx.Err() != nil || !peer.IsValid() || peer.IsOperator() {
		return
	}
	switch method {
	case getGraph, watchGraph:
		s.serveGraph(ctx, peer, conn, method == watchGraph)
	case confirmRole:
		var req roles.ConfirmRoleRequest
		if s.Confirm == nil || readProto(conn, &req, meshsession.MaxRoleRequest) != nil || !localmesh.ValidRole(req.Role) || req.Run == 0 {
			return
		}
		resp, err := s.Confirm(ctx, peer, &req)
		if err == nil && resp != nil && ctx.Err() == nil {
			_ = writeProto(conn, resp)
		}
	}
}

// ConfirmLite checks the exact advertised run. Caller cancellation or a
// truncated reply cannot count as a positive confirmation.
func ConfirmLite(ctx context.Context, node *localmesh.Node, peer meshid.Device, role string, run uint64) (bool, bool, error) {
	if !localmesh.ValidRole(role) || run == 0 {
		return false, false, errors.New("invalid mesh role confirmation")
	}
	request, err := proto.Marshal(&roles.ConfirmRoleRequest{Role: role, Run: run})
	if err != nil {
		return false, false, err
	}
	call, cancel := context.WithTimeout(ctx, meshsession.TLSAppSessionSetupTimeout)
	defer cancel()
	var resp roles.ConfirmRoleResponse
	err = meshsession.WithLiteRoleRPC(call, node, peer, confirmRole, request, func(conn net.Conn) error {
		return readProto(conn, &resp, meshsession.MaxRoleRequest)
	})
	if err != nil {
		return false, false, err
	}
	if err = call.Err(); err != nil {
		return false, false, err
	}
	return resp.Ready, resp.Ready && resp.Established, nil
}

func readProto(r io.Reader, msg proto.Message, limit int) error {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	return readProtoBody(r, header, msg, limit)
}

func readProtoBody(r io.Reader, header [2]byte, msg proto.Message, limit int) error {
	n := int(binary.BigEndian.Uint16(header[:]))
	if n > limit {
		return errors.New("mesh RPC frame exceeds limit")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	return proto.Unmarshal(buf, msg)
}

func writeProto(conn net.Conn, msg proto.Message) error {
	size := proto.Size(msg)
	if size > maxRoleReply {
		return errors.New("mesh RPC reply exceeds limit")
	}
	header := make([]byte, 2, 2+size)
	buf, err := proto.MarshalOptions{}.MarshalAppend(header, msg)
	if err != nil {
		return err
	}
	binary.BigEndian.PutUint16(buf, uint16(len(buf)-2))
	if err := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	n, err := conn.Write(buf)
	if err == nil && n != len(buf) {
		return io.ErrShortWrite
	}
	return err
}
