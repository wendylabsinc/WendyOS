package mcp

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

type fakeTelemetryServer struct {
	agentpb.UnimplementedWendyTelemetryServiceServer
	logBatches    []*agentpb.StreamLogsResponse
	metricBatches []*agentpb.StreamMetricsResponse
	traceBatches  []*agentpb.StreamTracesResponse
}

func (s *fakeTelemetryServer) StreamLogs(_ *agentpb.StreamLogsRequest, stream agentpb.WendyTelemetryService_StreamLogsServer) error {
	for _, b := range s.logBatches {
		if err := stream.Send(b); err != nil {
			return err
		}
	}
	return nil
}

func (s *fakeTelemetryServer) StreamMetrics(_ *agentpb.StreamMetricsRequest, stream agentpb.WendyTelemetryService_StreamMetricsServer) error {
	for _, b := range s.metricBatches {
		if err := stream.Send(b); err != nil {
			return err
		}
	}
	return nil
}

func (s *fakeTelemetryServer) StreamTraces(_ *agentpb.StreamTracesRequest, stream agentpb.WendyTelemetryService_StreamTracesServer) error {
	for _, b := range s.traceBatches {
		if err := stream.Send(b); err != nil {
			return err
		}
	}
	return nil
}

func startFakeTelemetryServer(t *testing.T, fake agentpb.WendyTelemetryServiceServer) *grpcclient.AgentConnection {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	g := grpc.NewServer()
	agentpb.RegisterWendyTelemetryServiceServer(g, fake)
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(func() { g.Stop() })

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return &grpcclient.AgentConnection{
		Conn:             conn,
		TelemetryService: agentpb.NewWendyTelemetryServiceClient(conn),
	}
}

type fakeMetricsReplayServer struct {
	agentpb.UnimplementedWendyTelemetryServiceServer
	batches  []*agentpb.StreamMetricsResponse
	requests chan *agentpb.StreamMetricsRequest
	canceled chan struct{}
}

func (s *fakeMetricsReplayServer) StreamMetrics(req *agentpb.StreamMetricsRequest, stream agentpb.WendyTelemetryService_StreamMetricsServer) error {
	s.requests <- req
	batches := s.batches
	if n := int(req.GetLastN()); n > 0 && len(batches) > n {
		batches = batches[len(batches)-n:]
	}
	for _, batch := range batches {
		if err := stream.Send(batch); err != nil {
			return err
		}
	}
	// Match the agent protocol: after replay, remain subscribed for live data.
	<-stream.Context().Done()
	close(s.canceled)
	return stream.Context().Err()
}

func metricReplayBatch(t *testing.T, timestamp uint64) *agentpb.StreamMetricsResponse {
	t.Helper()
	var batch agentpb.StreamMetricsResponse
	err := protojson.Unmarshal([]byte(fmt.Sprintf(`{"isHistory":true,"metrics":{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"cpu.time","unit":"s","sum":{"aggregationTemporality":"AGGREGATION_TEMPORALITY_CUMULATIVE","isMonotonic":true,"dataPoints":[{"timeUnixNano":"%d","asDouble":2}]}}]}]}]}}`, timestamp)), &batch)
	if err != nil {
		t.Fatal(err)
	}
	return &batch
}

func TestTelemetryMetricsHistoryKeepsLatestTailWithinBudgets(t *testing.T) {
	const first = uint64(1700000000000000001)
	fake := &fakeMetricsReplayServer{requests: make(chan *agentpb.StreamMetricsRequest, 1), canceled: make(chan struct{})}
	for i := uint64(0); i < 5; i++ {
		fake.batches = append(fake.batches, metricReplayBatch(t, first+i))
	}
	s := New(&config.Config{}, nil)
	s.SetConn(startFakeTelemetryServer(t, fake))
	result, err := s.callTool(context.Background(), "telemetry_metrics", map[string]any{"last_n": 5, "max_batches": 2, "max_records": 1, "app_name": "vision", "service_name": "camera", "metric_name_prefix": "cpu."})
	if err != nil || result.IsError {
		t.Fatalf("history: %v %v", result, err)
	}
	request := <-fake.requests
	if request.GetLastN() != 2 || request.GetAppName() != "vision" || request.GetServiceName() != "camera" || request.GetMetricNamePrefix() != "cpu." {
		t.Fatalf("wrong bounded replay request: %v", request)
	}
	rows := listPayload(t, result, "metrics")
	if len(rows) != 1 || rows[0]["timeUnixNano"] != fmt.Sprint(first+4) || rows[0]["isMonotonic"] != true || rows[0]["aggregationTemporality"] != "AGGREGATION_TEMPORALITY_CUMULATIVE" {
		t.Fatalf("row budget lost latest point or metric semantics: %v", rows)
	}
	data := structuredMap(t, result)
	if data["history_batches"] != 2 || data["omitted"] != 1 || data["newest_first"] != true {
		t.Fatalf("incorrect history metadata: %v", data)
	}
	select {
	case <-fake.canceled:
	case <-time.After(time.Second):
		t.Fatal("completed history collection retained a live subscription")
	}
}

func TestTelemetryMetricsSparseHistoryDoesNotWaitForLiveData(t *testing.T) {
	fake := &fakeMetricsReplayServer{requests: make(chan *agentpb.StreamMetricsRequest, 1), canceled: make(chan struct{}), batches: []*agentpb.StreamMetricsResponse{metricReplayBatch(t, 1700000000000000001), metricReplayBatch(t, 1700000001000000001)}}
	s := New(&config.Config{}, nil)
	s.SetConn(startFakeTelemetryServer(t, fake))
	started := time.Now()
	result, err := s.callTool(context.Background(), "telemetry_metrics", map[string]any{"last_n": 20, "max_batches": 20})
	if err != nil || result.IsError || time.Since(started) > time.Second {
		t.Fatalf("sparse history waited for live data: elapsed=%s result=%v error=%v", time.Since(started), result, err)
	}
	if len(listPayload(t, result, "metrics")) != 2 || structuredMap(t, result)["history_batches"] != 2 {
		t.Fatalf("sparse replay lost history: %v", result)
	}
	select {
	case <-fake.canceled:
	case <-time.After(time.Second):
		t.Fatal("idle history collection retained a live subscription")
	}
}

func TestTelemetryMetricsHistoryRespectsCallerCancellation(t *testing.T) {
	fake := &fakeMetricsReplayServer{requests: make(chan *agentpb.StreamMetricsRequest, 1), canceled: make(chan struct{})}
	s := New(&config.Config{}, nil)
	s.SetConn(startFakeTelemetryServer(t, fake))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel from the caller after the subscription opens, rather than racing
	// the client's deadline timer against the server's propagated deadline.
	go func() {
		select {
		case <-fake.requests:
			cancel()
		case <-ctx.Done():
		}
	}()
	started := time.Now()
	result, err := s.handleTelemetryMetrics(ctx, callToolReq("telemetry_metrics", map[string]any{"last_n": 20, "max_batches": 20}))
	if err != nil || result.IsError || len(listPayload(t, result, "metrics")) != 0 || time.Since(started) > time.Second {
		t.Fatalf("empty replay did not honor cancellation: %v %v", result, err)
	}
}

// subscribedTelemetryServer sends one batch per stream. With failure set it
// then fails the stream; otherwise it stays subscribed like the Agent. If the
// client forwarded a deadline, it plays the Agent's end of that deadline
// firing first: it ends the stream with atDeadline while the client's own
// timer is still pending. The real margin is under a millisecond; half the
// window keeps the outcome independent of scheduling.
type subscribedTelemetryServer struct {
	agentpb.UnimplementedWendyTelemetryServiceServer
	atDeadline error
	failure    error
}

func (s *subscribedTelemetryServer) finish(ctx context.Context) error {
	if s.failure != nil {
		return s.failure
	}
	if deadline, ok := ctx.Deadline(); ok {
		select {
		case <-time.After(time.Until(deadline) / 2):
			return s.atDeadline
		case <-ctx.Done():
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *subscribedTelemetryServer) StreamLogs(_ *agentpb.StreamLogsRequest, stream agentpb.WendyTelemetryService_StreamLogsServer) error {
	if err := stream.Send(&agentpb.StreamLogsResponse{Logs: &collogspb.ExportLogsServiceRequest{}}); err != nil {
		return err
	}
	return s.finish(stream.Context())
}

func (s *subscribedTelemetryServer) StreamMetrics(_ *agentpb.StreamMetricsRequest, stream agentpb.WendyTelemetryService_StreamMetricsServer) error {
	if err := stream.Send(&agentpb.StreamMetricsResponse{Metrics: &colmetricspb.ExportMetricsServiceRequest{}}); err != nil {
		return err
	}
	return s.finish(stream.Context())
}

func (s *subscribedTelemetryServer) StreamTraces(_ *agentpb.StreamTracesRequest, stream agentpb.WendyTelemetryService_StreamTracesServer) error {
	if err := stream.Send(&agentpb.StreamTracesResponse{Traces: &coltracepb.ExportTraceServiceRequest{}}); err != nil {
		return err
	}
	return s.finish(stream.Context())
}

var telemetryTools = []string{"telemetry_logs", "telemetry_metrics", "telemetry_traces"}

// The end of the collection window is a normal completion (WDY-4443). The
// Agent must not be able to end it first with a stream error, which used to
// discard the collected batches.
func TestTelemetryWindowEndReturnsCollectedBatches(t *testing.T) {
	window := 100 * time.Millisecond
	old := telemetryCollectionWindow
	telemetryCollectionWindow = window
	t.Cleanup(func() { telemetryCollectionWindow = old })
	for _, code := range []codes.Code{codes.Canceled, codes.DeadlineExceeded} {
		for _, tool := range telemetryTools {
			t.Run(tool+"/"+code.String(), func(t *testing.T) {
				s := New(&config.Config{}, nil)
				s.SetConn(startFakeTelemetryServer(t, &subscribedTelemetryServer{atDeadline: status.Error(code, "stream terminated by RST_STREAM with error code: CANCEL")}))
				started := time.Now()
				result, err := s.callTool(context.Background(), tool, map[string]any{"format": "otlp"})
				if err != nil || result.IsError {
					t.Fatalf("window end reported as a failure after %s: %v %v", time.Since(started), result, err)
				}
				if batches := listPayload(t, result, "batches"); len(batches) != 1 {
					t.Fatalf("collected batch lost: %v", batches)
				}
				if elapsed := time.Since(started); elapsed < window {
					t.Fatalf("collection ended after %s, before its %s window", elapsed, window)
				}
			})
		}
	}
}

// An Agent that never answers is a timeout when the window ends, not a
// cancellation: the window still behaves as a deadline on this side.
func TestTelemetrySilentAgentTimesOutAtWindowEnd(t *testing.T) {
	old := telemetryCollectionWindow
	telemetryCollectionWindow = 100 * time.Millisecond
	t.Cleanup(func() { telemetryCollectionWindow = old })
	// Connections are established by the kernel but never served.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	s := New(&config.Config{}, nil)
	s.SetConn(&grpcclient.AgentConnection{Conn: conn, TelemetryService: agentpb.NewWendyTelemetryServiceClient(conn)})
	for _, tool := range telemetryTools {
		result, err := s.callTool(context.Background(), tool, map[string]any{"format": "otlp"})
		if err != nil || !result.IsError {
			t.Fatalf("%s: silent Agent not reported: %v %v", tool, result, err)
		}
		if data := structuredMap(t, result); data["error_code"] != string(errCodeTimeout) || data["retryable"] != true {
			t.Fatalf("%s: wrong error: %v", tool, data)
		}
	}
}

func TestTelemetryStreamFailureDuringWindowIsAnError(t *testing.T) {
	for _, tc := range []struct {
		failure   codes.Code
		code      errorCode
		retryable bool
	}{
		{codes.Unavailable, errCodeDeviceUnreachable, true},
		{codes.PermissionDenied, errCodeEntitlementDenied, false},
		// Not the collection window: the Agent is never given it as a deadline.
		{codes.DeadlineExceeded, errCodeTimeout, true},
		{codes.Canceled, errCodeCancelled, false},
	} {
		for _, tool := range telemetryTools {
			t.Run(tool+"/"+tc.failure.String(), func(t *testing.T) {
				s := New(&config.Config{}, nil)
				s.SetConn(startFakeTelemetryServer(t, &subscribedTelemetryServer{failure: status.Error(tc.failure, "agent says no")}))
				started := time.Now()
				result, err := s.callTool(context.Background(), tool, map[string]any{"format": "otlp"})
				if err != nil || !result.IsError {
					t.Fatalf("stream failure hidden: %v %v", result, err)
				}
				data := structuredMap(t, result)
				if data["error_code"] != string(tc.code) || data["message"] != "agent says no" || data["retryable"] != tc.retryable {
					t.Fatalf("wrong error: %v", data)
				}
				if _, partial := data["batches"]; partial || time.Since(started) >= telemetryCollectionWindow {
					t.Fatalf("failure waited for the window or returned batches: elapsed=%s %v", time.Since(started), data)
				}
			})
		}
	}
}

func TestTelemetryMetricsRejectsInvalidHistoryWindow(t *testing.T) {
	s := New(&config.Config{}, nil)
	for _, value := range []any{0, -1, 101, 1.5, true, "20"} {
		result, err := s.handleTelemetryMetrics(context.Background(), callToolReq("telemetry_metrics", map[string]any{"last_n": value}))
		if err != nil || !result.IsError || !strings.Contains(toolResultText(t, result), "last_n") {
			t.Fatalf("invalid last_n accepted: %v, result=%v error=%v", value, result, err)
		}
	}
}

func TestTelemetryLogs_NotConnected(t *testing.T) {
	srv := New(&config.Config{}, nil)
	result, err := srv.callTool(context.Background(), "telemetry_logs", map[string]any{"format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected IsError=true when not connected")
	}
}

func TestTelemetryLogs_ReturnsJSON(t *testing.T) {
	fake := &fakeTelemetryServer{
		logBatches: []*agentpb.StreamLogsResponse{
			{}, {}, {Logs: &collogspb.ExportLogsServiceRequest{}}, {},
		},
	}
	conn := startFakeTelemetryServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "telemetry_logs", map[string]any{"max_batches": 1, "format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if batches := listPayload(t, result, "batches"); len(batches) != 1 {
		t.Errorf("expected 1 batch, got %d", len(batches))
	}
}

func TestTelemetryLogs_HasStructuredContent(t *testing.T) {
	fake := &fakeTelemetryServer{
		logBatches: []*agentpb.StreamLogsResponse{
			{Logs: &collogspb.ExportLogsServiceRequest{}},
		},
	}
	conn := startFakeTelemetryServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "telemetry_logs", map[string]any{"format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if _, ok := structuredMap(t, result)["batches"]; !ok {
		t.Error("telemetry_logs envelope is missing the batches key")
	}
}

func TestTelemetryLogs_EmptyReturnsEmptyList(t *testing.T) {
	fake := &fakeTelemetryServer{}
	conn := startFakeTelemetryServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "telemetry_logs", map[string]any{"format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	// An empty stream must still be an object envelope with the key present,
	// not a bare [] — conformant clients reject a non-object structuredContent.
	if batches := listPayload(t, result, "batches"); len(batches) != 0 {
		t.Errorf("expected no batches, got %v", batches)
	}
}

func TestTelemetryMetrics_ReturnsJSON(t *testing.T) {
	fake := &fakeTelemetryServer{
		metricBatches: []*agentpb.StreamMetricsResponse{
			{Metrics: &colmetricspb.ExportMetricsServiceRequest{}},
		},
	}
	conn := startFakeTelemetryServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "telemetry_metrics", map[string]any{"format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if batches := listPayload(t, result, "batches"); len(batches) != 1 {
		t.Errorf("expected 1 batch, got %d", len(batches))
	}
}

func TestTelemetryTraces_ReturnsJSON(t *testing.T) {
	fake := &fakeTelemetryServer{
		traceBatches: []*agentpb.StreamTracesResponse{
			{Traces: &coltracepb.ExportTraceServiceRequest{}},
		},
	}
	conn := startFakeTelemetryServer(t, fake)
	srv := New(&config.Config{}, nil)
	srv.SetConn(conn)

	result, err := srv.callTool(context.Background(), "telemetry_traces", map[string]any{"format": "otlp"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected error result: %v", result.Content)
	}
	if batches := listPayload(t, result, "batches"); len(batches) != 1 {
		t.Errorf("expected 1 batch, got %d", len(batches))
	}
}
