package meshpeer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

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

func TestLiteGraphWatchStopsOnDisconnect(t *testing.T) {
	stopped := make(chan struct{})
	s := LiteServer{Graph: func(ctx context.Context, peer meshid.Device, req *pb.CollectorRequest, watch bool, send func(*pb.TopologyFrame) error) error {
		defer close(stopped)
		if !watch {
			t.Error("expected watch")
		}
		tenant := peer.Tenant().UUID()
		for _, f := range []*pb.TopologyFrame{
			{Snapshot: pb.TopologyFrame_SNAPSHOT_BEGIN, Directory: &pb.Directory{TenantUuid: tenant[:]}},
			{Snapshot: pb.TopologyFrame_SNAPSHOT_END},
			{DropLink: []uint32{1}},
		} {
			if err := send(f); err != nil {
				return err
			}
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	c := serveTest(t, s, watchGraph)
	if err := writeProto(c, &pb.CollectorRequest{ExpectedRun: 7, IncludeDirectory: true}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []pb.TopologyFrame_Snapshot{pb.TopologyFrame_SNAPSHOT_BEGIN, pb.TopologyFrame_SNAPSHOT_END, pb.TopologyFrame_SNAPSHOT_DELTA} {
		f := new(pb.TopologyFrame)
		if err := readProto(c, f, maxRoleReply); err != nil || f.Snapshot != mode {
			t.Fatal(f, err)
		}
	}
	c.Close()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("lost viewer leaked demand")
	}
}

func TestLiteReporterWatch(t *testing.T) {
	for _, test := range []struct {
		name   string
		frames []*pb.TopologyFrame
		want   int
	}{
		{"baseline then delta", []*pb.TopologyFrame{{Snapshot: pb.TopologyFrame_SNAPSHOT_COMPLETE, Rows: []uint32{8, 1, 17}}, {DropLink: []uint32{1}}}, 2},
		{"missing baseline", []*pb.TopologyFrame{{DropLink: []uint32{1}}}, 0},
		{"unexpected projection", []*pb.TopologyFrame{{Snapshot: pb.TopologyFrame_SNAPSHOT_COMPLETE, Directory: &pb.Directory{}}}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			go func() {
				defer b.Close()
				for _, f := range test.frames {
					if err := writeProto(b, f); err != nil {
						return
					}
				}
			}()
			got := 0
			err := readLiteDirect(t.Context(), a, func(*pb.TopologyFrame) error { got++; return nil })
			if err == nil || got != test.want {
				t.Fatal(err, got)
			}
		})
	}
}

func TestLiteReporterWatchBoundsIncompleteUpdates(t *testing.T) {
	for _, test := range []struct {
		name                string
		partial             []byte
		interruptedBaseline bool
	}{
		{name: "first length byte", partial: []byte{0}},
		{name: "partial payload", partial: []byte{0, 2, 8}},
		{name: "unfinished snapshot", interruptedBaseline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				done := make(chan error, 1)
				go func() {
					done <- readLiteDirect(t.Context(), a, func(*pb.TopologyFrame) error { return nil })
				}()
				mode := pb.TopologyFrame_SNAPSHOT_COMPLETE
				if test.interruptedBaseline {
					mode = pb.TopologyFrame_SNAPSHOT_BEGIN
				}
				if err := writeProto(b, &pb.TopologyFrame{Snapshot: mode}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if !test.interruptedBaseline {
					// Silence between complete updates must remain free.
					time.Sleep(time.Hour)
					select {
					case err := <-done:
						t.Fatalf("idle watch expired: %v", err)
					default:
					}
					if err := b.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
						t.Fatal(err)
					}
					if _, err := b.Write(test.partial); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case err := <-done:
					if !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Fatalf("partial update: %v", err)
					}
				case <-time.After(time.Minute):
					t.Fatal("stalled update kept an old report current")
				}
			})
		})
	}
}

func TestLiteReporterWatchEOFAtFrameBoundary(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() { _ = writeProto(b, &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_COMPLETE}) }()
	err := readLiteDirect(t.Context(), a, func(*pb.TopologyFrame) error { return b.Close() })
	if err != io.EOF {
		t.Fatalf("watch after last complete frame: %v", err)
	}
}
