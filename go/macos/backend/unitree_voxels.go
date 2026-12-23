package backend

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

type VoxelSnapshot struct {
	Received   int64
	Resolution float64
	Count      int
	Preview    [][3]float32
}

// Capture just one accumulated map. This subscription needs neither a control
// handle nor a room pose and ends as soon as the packet arrives.
func (b *Backend) CaptureVoxelMap(attempt context.Context, session uint64, serial, path string) (VoxelSnapshot, error) {
	life, conn, done, err := b.deviceRPC(session)
	if err != nil {
		return VoxelSnapshot{}, err
	}
	defer done()
	ctx, cancel := context.WithTimeout(life, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(attempt, cancel)
	defer stop()
	stream, err := pb.NewWendyUnitreeRobotServiceClient(conn.Conn).Stream(ctx, &pb.UnitreeStreamRequest{Serial: serial, Topics: []string{sitenav.CloudTopic}})
	if err != nil {
		return VoxelSnapshot{}, err
	}
	message, err := stream.Recv()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return VoxelSnapshot{}, errors.New("No voxel map arrived from Go2 within 10 seconds.")
		}
		return VoxelSnapshot{}, err
	}
	cancel()
	packet := message.GetTopic()
	if packet.GetTopic() != sitenav.CloudTopic {
		return VoxelSnapshot{}, errors.New("Go2 returned an unexpected sensor packet.")
	}
	voxels, err := sitenav.DecodeVoxelMap(packet.Data, packet.Binary)
	if err != nil {
		return VoxelSnapshot{}, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return VoxelSnapshot{}, err
	}
	snapshot, err := writeVoxelPLY(attempt, f, voxels, packet.ReceivedUnixNanos)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(path)
	}
	return snapshot, err
}

func writeVoxelPLY(ctx context.Context, dst io.Writer, voxels sitenav.VoxelMap, received int64) (VoxelSnapshot, error) {
	s := VoxelSnapshot{Resolution: voxels.Resolution, Received: received, Count: voxels.Count()}
	const previewLimit = 64000
	stride := max(1, (s.Count+previewLimit-1)/previewLimit)
	s.Preview = make([][3]float32, 0, (s.Count+stride-1)/stride)
	w := bufio.NewWriterSize(dst, 64<<10)
	_, err := fmt.Fprintf(w, `ply
format binary_little_endian 1.0
comment frame odom, Z up, meters
comment received_unix_nanos %d
comment voxel_resolution %g
comment voxel_origin %g %g %g
element vertex %d
property float x
property float y
property float z
end_header
`, received, voxels.Resolution, voxels.Origin[0], voxels.Origin[1], voxels.Origin[2], s.Count)
	if err != nil {
		return VoxelSnapshot{}, err
	}
	index := 0
	for v := range voxels.Points {
		if index%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return VoxelSnapshot{}, err
			}
		}
		point := [3]float32{float32(v.X), float32(v.Y), float32(v.Z)}
		if index%stride == 0 {
			s.Preview = append(s.Preview, point)
		}
		index++
		buf := w.AvailableBuffer()
		for _, value := range point {
			buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(value))
		}
		if _, err := w.Write(buf); err != nil {
			return VoxelSnapshot{}, err
		}
	}
	return s, w.Flush()
}
