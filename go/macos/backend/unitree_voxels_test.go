package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type voxelReplay struct {
	pb.UnimplementedWendyUnitreeRobotServiceServer
	packet []byte
}

func (r voxelReplay) Stream(req *pb.UnitreeStreamRequest, stream grpc.ServerStreamingServer[pb.UnitreeStreamMessage]) error {
	if req.Serial != "test-go2" || len(req.Topics) != 1 || req.Topics[0] != sitenav.CloudTopic || req.Video {
		return errors.New("expected only the selected robot's voxel topic")
	}
	return stream.Send(&pb.UnitreeStreamMessage{Kind: &pb.UnitreeStreamMessage_Topic{Topic: &pb.UnitreeTopicMessage{
		Topic: sitenav.CloudTopic, Data: r.packet, Binary: true, ReceivedUnixNanos: 42,
	}}})
}

func TestVoxelExportWithoutRoomOrOdometry(t *testing.T) {
	packet, err := os.ReadFile("../../internal/twinrobot/sitenav/testdata/occupied-wall-cloud.bin")
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	defer listener.Close()
	server := grpc.NewServer()
	pb.RegisterWendyUnitreeRobotServiceServer(server, voxelReplay{packet: packet})
	go server.Serve(listener)
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///fixture", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	b := New()
	b.conn = grpcclient.NewFromConn(conn)
	b.life, b.stop = context.WithCancel(context.Background())
	b.session = 1
	defer b.Shutdown()
	path := filepath.Join(t.TempDir(), "snapshot.ply")
	s, err := b.CaptureVoxelMap(t.Context(), b.session, "test-go2", path)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header, body, ok := bytes.Cut(out, []byte("end_header\n"))
	if !ok || s.Count != 32684 || len(body) != s.Count*12 || !bytes.Contains(header, []byte("comment voxel_origin -3.225 -3.175 -0.575\n")) {
		t.Fatalf("invalid export with %d points, header %q", s.Count, header)
	}
	// All XYZ triples from an independent decode of the recorded occupancy grid.
	if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != "2b253b201cee675c91a8ed30f3ca251eae595844b7711bc1b186a3fdc6d01712" {
		t.Fatalf("exported coordinates differ from the packet: %s", got)
	}
	if len(s.Preview) != s.Count {
		t.Fatalf("invalid preview size %d", len(s.Preview))
	}
}

func TestVoxelPreviewSamplingPreservesFullExport(t *testing.T) {
	// Offset the entire map beyond the local navigation radius. Fill four
	// layers to exercise preview sampling and all three axes.
	m := sitenav.VoxelMap{Origin: [3]float64{30, -20, 4}, Resolution: .05, Occupancy: bytes.Repeat([]byte{0xff}, 4*2048)}
	var out bytes.Buffer
	s, err := writeVoxelPLY(context.Background(), &out, m, 12)
	if err != nil {
		t.Fatal(err)
	}
	header, body, ok := bytes.Cut(out.Bytes(), []byte("end_header\n"))
	if !ok || !bytes.Contains(header, []byte("element vertex 65536\n")) || s.Count != 65536 || len(body) != 65536*12 || len(s.Preview) >= s.Count || len(s.Preview) > 64000 {
		t.Fatalf("unexpected export: %d preview, %d vertices, %d bytes", len(s.Preview), s.Count, len(body))
	}
	for i := range s.Count {
		want := [3]float32{float32(30 + float64(i%128)*.05), float32(-20 + float64(i/128%128)*.05), float32(4 + float64(i/(128*128))*.05)}
		for k, coord := range want {
			if got := math.Float32frombits(binary.LittleEndian.Uint32(body[i*12+k*4:])); got != coord {
				t.Fatalf("vertex %d axis %d = %g, want %g", i, k, got, coord)
			}
		}
		if i%2 == 0 && s.Preview[i/2] != want {
			t.Fatalf("preview differs at vertex %d", i)
		}
	}
}
