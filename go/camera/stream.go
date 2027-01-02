// Package camera streams video over an existing Wendy agent connection.
package camera

import (
	"context"
	"strconv"

	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// VideoClient is the part of pb.WendyVideoServiceClient needed by Open.
type VideoClient interface {
	StreamVideo(context.Context, *pb.StreamVideoRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error)
}

// Stream receives frames in order. Call Recv from one goroutine at a time.
// A receive error ends the subscription.
type Stream interface {
	Recv() (*pb.VideoFrame, error)
}

// Open subscribes to video until ctx is canceled or the stream ends. The caller
// owns the connection and must cancel ctx if it stops reading early.
//
// If the agent reports a missing IP camera login during Open or Recv, resolve
// can supply credentials to the agent for the reported device ID. Returning nil
// retries the same request once. Leave resolve nil to pass errors through.
// Keep req and opts unchanged while the subscription is active.
func Open(ctx context.Context, client VideoClient, req *pb.StreamVideoRequest, resolve func(context.Context, uint32) error, opts ...grpc.CallOption) (Stream, error) {
	stream, err := client.StreamVideo(ctx, req, opts...)
	if resolve == nil {
		return stream, err
	}
	retry := func(err error) (Stream, error) {
		id, ok := cameraNeedsCredentials(err)
		if !ok {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := resolve(ctx, id); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return client.StreamVideo(ctx, req, opts...)
	}
	if err != nil {
		return retry(err)
	}
	// Server handlers normally report status on Recv. Only wrap the original
	// stream so a rejected replacement login cannot trigger another prompt.
	return &credentialStream{stream: stream, retry: retry}, nil
}

type credentialStream struct {
	stream Stream
	retry  func(error) (Stream, error)
}

func (s *credentialStream) Recv() (*pb.VideoFrame, error) {
	frame, err := s.stream.Recv()
	if err == nil || s.retry == nil {
		return frame, err
	}
	next, err := s.retry(err)
	s.retry = nil
	if err != nil {
		return nil, err
	}
	s.stream = next
	return next.Recv()
}

func cameraNeedsCredentials(err error) (uint32, bool) {
	info := streamreason.Info(err)
	if info == nil || info.GetReason() != streamreason.IPCameraNoCredentials {
		return 0, false
	}
	id, err := strconv.ParseUint(info.GetMetadata()["device_id"], 10, 32)
	return uint32(id), err == nil
}

// IsProducerRestart reports whether the agent ended a stream to replace its
// capture pipeline. A viewer that rejoins should start a fresh decoder since
// the new producer can have different encoding parameters.
func IsProducerRestart(err error) bool {
	return streamreason.Has(err, streamreason.CameraProducerRestarted)
}

// NeedsCredentials distinguishes a camera login challenge from a Wendy account error.
func NeedsCredentials(err error) bool {
	_, ok := cameraNeedsCredentials(err)
	return ok
}
