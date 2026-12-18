package camera_test

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func ExampleOpen() {
	// Use an existing agent connection. This example supplies an in-memory one.
	conn, closeAgent := exampleAgent()
	defer closeAgent()
	video := pb.NewWendyVideoServiceClient(conn)

	// Cancel just this subscription when we stop reading.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := &pb.StreamVideoRequest{StableId: "by-id:front", Codec: pb.VideoCodec_VIDEO_CODEC_H264}
	stream, err := camera.Open(ctx, video, req, nil)
	if err != nil {
		fmt.Println(err)
		return
	}
	chunk, err := stream.Recv()
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println("received bytes:", len(chunk.GetData()))
	// Output: received bytes: 5
}
