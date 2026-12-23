package telemetry

import (
	"context"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	resources "go.opentelemetry.io/proto/otlp/resource/v1"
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
	VisitRawLogs(frame, func(resource *resources.Resource, record *logs.LogRecord) {
		emit(DecodeLog(record, resource.GetAttributes()))
	})
}

// VisitRawLogs visits OTLP records in wire order with their inherited
// resource. Use this when a renderer needs the original severity or metadata.
func VisitRawLogs(frame *pb.StreamLogsResponse, emit func(*resources.Resource, *logs.LogRecord)) {
	for _, resource := range frame.GetLogs().GetResourceLogs() {
		for _, scope := range resource.GetScopeLogs() {
			for _, record := range scope.GetLogRecords() {
				emit(resource.GetResource(), record)
			}
		}
	}
}
