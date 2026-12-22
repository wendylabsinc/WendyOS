package telemetry_test

import (
	"context"
	"errors"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/telemetry"
	"testing"
)

type countStream struct{ calls int }

func (s *countStream) Recv() (*pb.StreamLogsResponse, error) {
	s.calls++
	return &pb.StreamLogsResponse{}, nil
}
func TestConsumerCanCancelBeforeNextRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream := &countStream{}
	err := telemetry.Follow(ctx, stream, func(frame *pb.StreamLogsResponse) {
		telemetry.VisitLogs(frame, func(*telemetry.LogRecord) { t.Fatal("heartbeat emitted log") })
		cancel()
	})
	if !errors.Is(err, context.Canceled) || stream.calls != 1 {
		t.Fatal(err, stream.calls)
	}
}
