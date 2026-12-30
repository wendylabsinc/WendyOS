package meshpeer

import (
	"context"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
)

func TestLiteGetGraph(t *testing.T) {
	for _, test := range []struct {
		name   string
		req    *pb.CollectorRequest
		reject bool
	}{
		{"full", &pb.CollectorRequest{ExpectedRun: 1, IncludeDirectory: true}, false},
		{"no role", &pb.CollectorRequest{IncludeDirectory: true}, true},
		{"no directory", &pb.CollectorRequest{ExpectedRun: 1}, true},
		{"other tenant", &pb.CollectorRequest{ExpectedRun: 2, IncludeDirectory: true}, true},
		{"oversized", &pb.CollectorRequest{ExpectedRun: 3, IncludeDirectory: true}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := LiteServer{Graph: func(ctx context.Context, peer meshid.Device, req *pb.CollectorRequest, watch bool, send func(*pb.TopologyFrame) error) error {
				if watch || req.ExpectedRun == 0 || !req.IncludeDirectory {
					t.Error("unexpected request admitted")
				}
				tenant := peer.Tenant().UUID()
				if req.ExpectedRun == 2 {
					tenant[0]++
				}
				f := &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_COMPLETE, Directory: &pb.Directory{TenantUuid: tenant[:]}}
				if req.ExpectedRun == 3 {
					f.Rows = make([]uint32, maxRoleReply)
				}
				return send(f)
			}}
			c := serveTest(t, s, getGraph)
			if err := writeProto(c, test.req); err != nil {
				t.Fatal(err)
			}
			var f pb.TopologyFrame
			err := readProto(c, &f, maxRoleReply)
			if test.reject {
				if err != io.EOF {
					t.Fatalf("accepted or truncated: %v", err)
				}
			} else if err != nil || len(f.GetDirectory().GetTenantUuid()) != 16 {
				t.Fatal(err)
			}
		})
	}
}
