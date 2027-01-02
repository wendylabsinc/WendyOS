package telemetry

import (
	"context"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// LogStream is a single subscription opened with the same context as Follow.
type LogStream interface {
	Recv() (*pb.StreamLogsResponse, error)
}

// Follow reads until cancellation or a terminal stream error, including EOF.
// The consumer receives complete frames in order with no unbounded buffering.
// The caller owns cancellation, replay, and reconnection policy.
func Follow(ctx context.Context, s LogStream, consume func(*pb.StreamLogsResponse)) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame, err := s.Recv()
		if err != nil {
			return err
		}
		consume(frame)
	}
}

// VisitLogs normalizes records in wire order. Heartbeats yield no records.
func VisitLogs(frame *pb.StreamLogsResponse, emit func(*LogRecord)) {
	for _, resource := range frame.GetLogs().GetResourceLogs() {
		for _, scope := range resource.GetScopeLogs() {
			for _, record := range scope.GetLogRecords() {
				emit(DecodeLog(record, resource.GetResource().GetAttributes()))
			}
		}
	}
}
