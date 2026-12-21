package services

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
)

// fakeLogsClient implements collogspb.LogsServiceClient.
type fakeLogsClient struct {
	mu      sync.Mutex
	calls   []*collogspb.ExportLogsServiceRequest
	errOnce error
}

func (f *fakeLogsClient) Export(ctx context.Context, in *collogspb.ExportLogsServiceRequest, opts ...grpc.CallOption) (*collogspb.ExportLogsServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errOnce != nil {
		err := f.errOnce
		f.errOnce = nil
		return nil, err
	}
	f.calls = append(f.calls, in)
	return &collogspb.ExportLogsServiceResponse{}, nil
}

func (f *fakeLogsClient) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

// fakeMetricsClient implements colmetricspb.MetricsServiceClient.
type fakeMetricsClient struct {
	mu    sync.Mutex
	calls []*colmetricspb.ExportMetricsServiceRequest
}

func (f *fakeMetricsClient) Export(ctx context.Context, in *colmetricspb.ExportMetricsServiceRequest, opts ...grpc.CallOption) (*colmetricspb.ExportMetricsServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

func (f *fakeMetricsClient) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

// fakeTraceClient implements coltracepb.TraceServiceClient.
type fakeTraceClient struct {
	mu    sync.Mutex
	calls []*coltracepb.ExportTraceServiceRequest
}

func (f *fakeTraceClient) Export(ctx context.Context, in *coltracepb.ExportTraceServiceRequest, opts ...grpc.CallOption) (*coltracepb.ExportTraceServiceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func (f *fakeTraceClient) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

// logReqWithSensitive builds a log request whose record carries a deny-listed
// attribute, used to assert export-time scrubbing.
func logReqWithSensitive(body string) *collogspb.ExportLogsServiceRequest {
	return &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{{
					Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: body}},
					Attributes: []*commonpb.KeyValue{
						{Key: "password", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "hunter2"}}},
						{Key: "ok", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "1"}}},
					},
				}},
			}},
		}},
	}
}

func TestCloudFlusher_ExportsAllSignals(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
	for _, body := range []string{"first", "second", "third"} {
		buf.PublishLogs(makeLogReq(body))
	}
	buf.PublishMetrics(makeMetricReq("m"))
	buf.PublishMetrics(makeMetricReq("m2"))
	buf.PublishTraces(makeTraceReq("s"))
	buf.PublishTraces(makeTraceReq("s2"))

	logs, metrics, traces := &fakeLogsClient{}, &fakeMetricsClient{}, &fakeTraceClient{}
	flusher := NewCloudFlusher(zap.NewNop(), buf, 1, 2)

	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if logs.count() != 1 || metrics.count() != 1 || traces.count() != 1 {
		t.Fatalf("want one request per signal, got %d logs, %d metrics, %d traces", logs.count(), metrics.count(), traces.count())
	}
	if len(logs.calls[0].ResourceLogs) != 3 || len(metrics.calls[0].ResourceMetrics) != 2 || len(traces.calls[0].ResourceSpans) != 2 {
		t.Fatal("batched exports lost resources")
	}
	for i, want := range []string{"first", "second", "third"} {
		if got := logs.calls[0].ResourceLogs[i].ScopeLogs[0].LogRecords[0].Body.GetStringValue(); got != want {
			t.Errorf("log %d = %q, want %q", i, got, want)
		}
	}
	if metrics.calls[0].ResourceMetrics[1].ScopeMetrics[0].Metrics[0].Name != "m2" ||
		traces.calls[0].ResourceSpans[1].ScopeSpans[0].Spans[0].Name != "s2" {
		t.Fatal("batched metrics or spans out of order")
	}
}

func TestCloudFlusher_AdvancesCursorPerSignal(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
	buf.PublishLogs(makeLogReq("log"))

	logs, metrics, traces := &fakeLogsClient{}, &fakeMetricsClient{}, &fakeTraceClient{}
	flusher := NewCloudFlusher(zap.NewNop(), buf, 1, 2)

	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("first runOnce: %v", err)
	}
	if logs.count() != 1 {
		t.Fatalf("want 1 export, got %d", logs.count())
	}
	// Second pass: cursor advanced, nothing new to export.
	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("second runOnce: %v", err)
	}
	if logs.count() != 1 {
		t.Errorf("cursor did not advance: want 1 total export, got %d", logs.count())
	}
}

func TestCloudFlusher_RetryOnError(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
	buf.PublishLogs(makeLogReq("retry-me"))
	buf.PublishMetrics(makeMetricReq("available"))
	buf.PublishTraces(makeTraceReq("available"))

	logs := &fakeLogsClient{errOnce: errors.New("transient error")}
	metrics, traces := &fakeMetricsClient{}, &fakeTraceClient{}
	flusher := NewCloudFlusher(zap.NewNop(), buf, 1, 2)

	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err == nil {
		t.Fatal("expected error on first pass, got nil")
	}
	if logs.count() != 0 {
		t.Errorf("want 0 successful exports after error, got %d", logs.count())
	}
	if metrics.count() != 1 || traces.count() != 1 {
		t.Fatal("a log failure blocked the other signals")
	}
	// Second pass: error cleared, only the uncommitted signal is retried.
	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("second runOnce: %v", err)
	}
	if logs.count() != 1 {
		t.Errorf("want 1 export after retry, got %d", logs.count())
	}
	if metrics.count() != 1 || traces.count() != 1 {
		t.Fatal("a log failure replayed successful signals")
	}
	got := logs.calls[0].GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetBody().GetStringValue()
	if got != "retry-me" {
		t.Errorf("re-sent frame body: want %q, got %q", "retry-me", got)
	}
}

func TestCloudFlusher_EmptyBuffer(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
	logs, metrics, traces := &fakeLogsClient{}, &fakeMetricsClient{}, &fakeTraceClient{}
	flusher := NewCloudFlusher(zap.NewNop(), buf, 1, 2)

	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("expected nil on empty buffer, got %v", err)
	}
	if logs.count()+metrics.count()+traces.count() != 0 {
		t.Errorf("expected no exports on empty buffer")
	}
}

func TestCloudFlusher_ScrubsBeforeExport(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
	buf.PublishLogs(logReqWithSensitive("body"))

	logs, metrics, traces := &fakeLogsClient{}, &fakeMetricsClient{}, &fakeTraceClient{}
	flusher := NewCloudFlusher(zap.NewNop(), buf, 1, 2)

	if _, err := flusher.runOnce(context.Background(), logs, metrics, traces); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if logs.count() != 1 {
		t.Fatalf("want 1 export, got %d", logs.count())
	}
	attrs := logs.calls[0].GetResourceLogs()[0].GetScopeLogs()[0].GetLogRecords()[0].GetAttributes()
	if len(attrs) != 1 || attrs[0].GetKey() != "ok" {
		t.Errorf("sensitive attr not scrubbed before export: %+v", attrs)
	}
}

func TestCloudFlusher_ExplicitEmptyKeepsTelemetryLocal(t *testing.T) {
	t.Setenv("WENDY_TELEMETRY_URL", "")
	t.Setenv("WENDY_DEVICE_CLOUD_URL", "https://devices.example:443")
	for _, enrolled := range []bool{false, true} {
		name := "unenrolled"
		if enrolled {
			name = "enrolled"
		}
		t.Run(name, func(t *testing.T) {
			buf, _ := makeTestBuffer(t, 10*1024*1024, 1*1024*1024)
			buf.PublishLogs(makeLogReq("keep-local"))
			core, observed := observer.New(zap.InfoLevel)
			provisioning := &ProvisioningService{
				enrolled:     enrolled,
				cloudHost:    "api.wendy.dev:443",
				principalURI: "spiffe://wendy.sh/tenant/t/device/d",
			}
			flusher := NewCloudFlusherWithProvisioning(zap.New(core), buf, provisioning)

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			flusher.Run(ctx)
			if ctx.Err() != nil {
				t.Fatal("Run waited for enrollment or attempted to dial without a collector")
			}
			entries := observed.All()
			if len(entries) != 1 || entries[0].Level != zap.InfoLevel || entries[0].Message != "cloud flusher: WENDY_TELEMETRY_URL explicitly disables telemetry uploads" {
				t.Fatalf("want one disabled-upload info message, got %+v", entries)
			}

			// Disabling exports must leave the buffered frame and cursor intact.
			logs := &fakeLogsClient{}
			if _, err := flusher.runOnce(context.Background(), logs, &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
				t.Fatalf("export retained frame: %v", err)
			}
			if logs.count() != 1 {
				t.Fatalf("want one retained frame, got %d", logs.count())
			}
		})
	}
}

func TestTelemetryCloudEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		endpoint string
		want     string
		wantErr  bool
	}{
		{name: "empty"},
		{name: "disabled", endpoint: "off"},
		{name: "https", endpoint: "https://collector.example:4317", want: "collector.example:4317"},
		{name: "default port", endpoint: "collector.example", want: "collector.example:443"},
		{name: "explicit host", endpoint: "api.wendy.dev:443", want: "api.wendy.dev:443"},
		{name: "insecure URL", endpoint: "http://collector.example:4317", wantErr: true},
		{name: "URL path", endpoint: "https://collector.example/v1/logs", wantErr: true},
		{name: "URL credentials", endpoint: "https://user:password@collector.example", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, err := telemetryCloudEndpoint(tc.endpoint)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("telemetryCloudEndpoint(%q) accepted invalid endpoint %q", tc.endpoint, endpoint)
				}
				return
			}
			if err != nil || endpoint != tc.want {
				t.Fatalf("telemetryCloudEndpoint(%q) = %q, %v; want %q", tc.endpoint, endpoint, err, tc.want)
			}
		})
	}
}

func TestHostedTelemetryEndpoint(t *testing.T) {
	const tenant = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	leaf, _ := deviceIdentityCertPEM(t, tenant, "robot")
	other, _ := deviceIdentityCertPEM(t, tenant, "second")
	host, err := hostedIngestHost(leaf)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cloud, want string }{
		{"api.wendy.dev:443", host + ":443"},
		{"https://api.wendy.dev/", host + ":443"},
		{"api.dev.wendy.sh", "uuid-" + tenant + ".ingest.data.wendy.sh:443"},
		{"api.dev.wendy.dev:443", "uuid-" + tenant + ".ingest.data.wendy.sh:443"},
		{"", ""},
		{"api.wendy.dev:9443", ""},
		{"devices.wendy.dev:443", ""},
		{"http://api.wendy.dev", ""},
		{"api.example.com", ""},
	} {
		got, owner, err := hostedTelemetryEndpoint(tc.cloud, leaf)
		if got != tc.want || (err != nil) != (tc.want == "") || (owner == "") != (tc.want == "") {
			t.Errorf("cloud %q: endpoint=%q, owner=%q, err=%v", tc.cloud, got, owner, err)
		}
	}
	if got, _, err := hostedTelemetryEndpoint("api.wendy.dev:443", "invalid certificate"); err == nil || got != "" {
		t.Errorf("invalid identity resolved to %q", got)
	}
	_, a, _ := hostedTelemetryEndpoint("api.wendy.dev", leaf)
	_, b, _ := hostedTelemetryEndpoint("api.wendy.dev", other)
	if a == b {
		t.Fatal("different devices shared a cursor owner")
	}
}

func TestCloudFlusher_DefaultUsesEnrollment(t *testing.T) {
	t.Setenv("WENDY_TELEMETRY_URL", "")
	if err := os.Unsetenv("WENDY_TELEMETRY_URL"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WENDY_DEVICE_CLOUD_URL", "https://devices.example")
	t.Setenv("WENDY_DATA_INGEST_URL", "https://campaign.example")
	leaf, key := deviceIdentityCertPEM(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "robot")
	svc := &ProvisioningService{enrolled: true, cloudHost: "api.wendy.dev:443", certPEM: leaf, keyPEM: []byte(key)}
	buf, _ := makeTestBuffer(t, 10<<20, 1<<20)
	buf.PublishLogs(makeLogReq("local only"))
	flusher := NewCloudFlusherWithProvisioning(zap.NewNop(), buf, svc)
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	// The initial pass establishes the scope without sending any pre-enrollment
	// data. The gRPC client is lazy, so this test never contacts a collector.
	flusher.Run(ctx)
	for _, sig := range []SignalType{SignalLogs, SignalMetrics, SignalTraces} {
		cur := buf.LoadCursor(sig)
		if !strings.HasPrefix(cur.Owner, "uuid-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa.ingest.data.wendy.dev:443/") || cur.File == "" {
			t.Fatalf("%s was not initialized for the enrolled device: %+v", sig, cur)
		}
	}
}

func TestCloudFlusher_HostedCursorResumesOnlyForSameDevice(t *testing.T) {
	buf, dir := makeTestBuffer(t, 10<<20, 1<<20)
	logs := &fakeLogsClient{}
	flush := func(b *TelemetryBuffer, owner string) {
		t.Helper()
		f := NewCloudFlusher(zap.NewNop(), b, 0, 0)
		f.owner = owner
		if _, err := f.runOnce(t.Context(), logs, &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
			t.Fatal(err)
		}
	}
	buf.PublishLogs(makeLogReq("unscoped"))
	flush(buf, "first")
	buf.PublishLogs(makeLogReq("before restart"))
	restarted := NewTelemetryBuffer(TelemetryBufferConfig{Dir: dir}, NewTelemetryBroadcaster(), nopLogger())
	flush(restarted, "first")
	restarted.PublishLogs(makeLogReq("previous enrollment"))
	flush(restarted, "second")
	t.Setenv("WENDY_TELEMETRY_URL", "off")
	NewCloudFlusher(zap.NewNop(), restarted, 0, 0).Run(t.Context())
	restarted.PublishLogs(makeLogReq("opted out"))
	flush(restarted, "second")
	restarted.PublishLogs(makeLogReq("new enrollment"))
	flush(restarted, "second")
	if logs.count() != 2 {
		t.Fatalf("expected two scoped exports, got %d", logs.count())
	}
	for i, want := range []string{"before restart", "new enrollment"} {
		groups := logs.calls[i].GetResourceLogs()
		if len(groups) != 1 || groups[0].ScopeLogs[0].LogRecords[0].Body.GetStringValue() != want {
			t.Fatalf("export %d crossed an enrollment boundary", i)
		}
	}
	if got := len(restarted.ReadLastN(SignalLogs, 10)); got != 5 {
		t.Errorf("local history has %d frames, want 5", got)
	}
}

func TestCloudFlusher_BoundsBatchAcrossSegments(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10<<20, 700<<10)
	for _, body := range []string{"a", "b", "c"} {
		buf.PublishLogs(makeLogReq(strings.Repeat(body, 600<<10)))
	}
	logs := &fakeLogsClient{}
	f := NewCloudFlusher(zap.NewNop(), buf, 0, 0)
	for i, want := range []string{"a", "b", "c"} {
		if _, err := f.runOnce(t.Context(), logs, &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
			t.Fatal(err)
		}
		if logs.count() != i+1 || len(logs.calls[i].ResourceLogs) != 1 {
			t.Fatalf("lost or oversized batch at pass %d", i)
		}
		got := logs.calls[i].ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.GetStringValue()
		if got != strings.Repeat(want, maxLogBodyBytes) {
			t.Fatalf("incorrect order or size at pass %d", i)
		}
	}
}

func TestCloudFlusher_SanitizeKeepsBatchEncodable(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10<<20, 1<<20)
	buf.PublishLogs(makeLogReq("unaffected"))
	buf.PublishLogs(makeLogReq(strings.Repeat("x", maxLogBodyBytes-1) + "界"))
	f := NewCloudFlusher(zap.NewNop(), buf, 0, 0)
	logs := &fakeLogsClient{}
	if _, err := f.runOnce(t.Context(), logs, &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
		t.Fatal(err)
	}
	if len(logs.calls) != 1 || len(logs.calls[0].ResourceLogs) != 2 {
		t.Fatal("expected one complete batch")
	}
	if _, err := proto.Marshal(logs.calls[0]); err != nil {
		t.Fatalf("batch cannot be sent: %v", err)
	}
}

func TestCloudFlusher_CoalescesHostedTrafficButDrainsBacklog(t *testing.T) {
	buf, _ := makeTestBuffer(t, 10<<20, 1<<20)
	f := NewCloudFlusher(zap.NewNop(), buf, 0, 0)
	logs := &fakeLogsClient{}
	check := func(want time.Duration) {
		t.Helper()
		delay, err := f.runOnce(t.Context(), logs, &fakeMetricsClient{}, &fakeTraceClient{})
		if err != nil || delay != want {
			t.Fatalf("next pass in %v, %v; want %v", delay, err, want)
		}
	}
	check(2 * time.Second)
	f.owner = "hosted"
	check(time.Minute)
	for range cloudFlusherFramesPerPass + 1 {
		buf.PublishLogs(makeLogReq("event"))
	}
	check(2 * time.Second)
	check(time.Minute)
	if len(logs.calls) != 2 || len(logs.calls[0].ResourceLogs) != cloudFlusherFramesPerPass || len(logs.calls[1].ResourceLogs) != 1 {
		t.Fatal("a full batch must not delay the remainder of the queue")
	}
}
