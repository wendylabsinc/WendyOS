package services

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// Exercise the actual disk buffer, export sanitizer and OTLP wire encoding
// without an enrolled device or an external collector.
func TestContainerCrashExport(t *testing.T) {
	sink := NewTelemetryBroadcaster()
	id, logs := sink.SubscribeLogs()
	defer sink.UnsubscribeLogs(id)
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	collogspb.RegisterLogsServiceServer(server, NewOTELLogsReceiver(sink))
	go server.Serve(listener)
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///collector", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	buf, _ := makeTestBuffer(t, 1<<20, 1<<16)
	manager := NewContainerLogManager(zap.NewNop(), buf)
	exited := time.Now().Add(-time.Second)
	manager.RegisterApp("app_worker", "different-run")
	manager.PublishCrash(ContainerCrash{Name: "app_worker", Version: "1.2.3", ExitedAt: exited, Code: 137, Reason: "oom_killed"})
	flusher := NewCloudFlusher(zap.NewNop(), buf, 0, 0)
	for range 2 {
		if err := flusher.runOnce(t.Context(), collogspb.NewLogsServiceClient(conn), &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(logs) != 1 {
		t.Fatalf("got %d exports after two passes, want one", len(logs))
	}
	resource := (<-logs).GetResourceLogs()[0]
	scope := resource.GetScopeLogs()[0]
	log := scope.GetLogRecords()[0]
	if scope.GetScope().GetName() != "wendy.container" || log.EventName != "wendy.app.crash" ||
		log.SeverityNumber != logspb.SeverityNumber_SEVERITY_NUMBER_FATAL || log.SeverityText != "FATAL" ||
		log.TimeUnixNano != uint64(exited.UnixNano()) || log.ObservedTimeUnixNano < log.TimeUnixNano ||
		!strings.Contains(log.Body.GetStringValue(), "out-of-memory") {
		t.Fatalf("wrong crash log: %v", resource)
	}
	fields := make(map[string]*commonpb.AnyValue)
	for _, attr := range append(resource.Resource.Attributes, log.Attributes...) {
		fields[attr.Key] = attr.Value
	}
	if fields["service.name"].GetStringValue() != "app_worker" || fields["service.version"].GetStringValue() != "1.2.3" ||
		fields["event.name"].GetStringValue() != log.EventName || fields["process.exit.code"].GetIntValue() != 137 ||
		fields["wendy.app.exit.reason"].GetStringValue() != "oom_killed" || len(log.Attributes) != 3 {
		t.Fatalf("wrong attributes: %v", fields)
	}
}

func TestFatalExceptionExport(t *testing.T) {
	stack := strings.Repeat("frame\n", 500)
	for _, transport := range []string{"grpc", "http"} {
		t.Run(transport, func(t *testing.T) {
			buf, _ := makeTestBuffer(t, 1<<20, 1<<16)
			req := logReqWithSensitive("unexpected failure")
			log := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
			log.EventName = "exception"
			log.SeverityNumber = logspb.SeverityNumber_SEVERITY_NUMBER_FATAL
			log.Attributes = append(log.Attributes, kv("exception.type", "ExampleError"),
				kv("exception.message", "unexpected failure"), kv("exception.stacktrace", stack))
			if transport == "grpc" {
				if _, err := NewOTELLogsReceiver(buf).Export(t.Context(), req); err != nil {
					t.Fatal(err)
				}
			} else {
				wire, err := proto.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
				r := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(wire))
				w := httptest.NewRecorder()
				NewOTELHTTPReceiver(zap.NewNop(), buf).server.Handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatal(w.Code)
				}
			}
			sink := &fakeLogsClient{}
			if err := NewCloudFlusher(zap.NewNop(), buf, 0, 0).runOnce(t.Context(), sink, &fakeMetricsClient{}, &fakeTraceClient{}); err != nil {
				t.Fatal(err)
			}
			got := sink.calls[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
			// Only the denylisted password attribute should have been removed.
			log.Attributes = log.Attributes[1:]
			if !proto.Equal(got, log) {
				t.Fatal("exception data was modified or sensitive attribute leaked")
			}
		})
	}
}

func TestFatalExceptionStackBudget(t *testing.T) {
	large := strings.Repeat("界", maxLogBodyBytes)
	for _, tc := range []struct {
		num      logspb.SeverityNumber
		text     string
		extended bool
	}{
		{21, "", true}, {24, "", true}, {0, "fatal", true},
		{0, "ERROR", false}, {17, "FATAL", false}, {25, "FATAL", false},
	} {
		req := makeLogReq(large)
		lr := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
		lr.SeverityNumber, lr.SeverityText = tc.num, tc.text
		lr.Attributes = []*commonpb.KeyValue{kv("exception.stacktrace", large), kv("other", large), kv(large, large)}
		sanitizeLogs(req)
		if _, err := proto.Marshal(req); err != nil {
			t.Fatalf("split a UTF-8 character: %v", err)
		}
		stack := lr.Attributes[0].Value.GetStringValue()
		if len(stack) > maxFatalStackBytes || (len(stack) > maxLabelValLen) != tc.extended ||
			strings.HasSuffix(stack, "\n[truncated]") != tc.extended {
			t.Errorf("severity %d / %q: wrong trace budget (%d bytes)", tc.num, tc.text, len(stack))
		}
		if len(lr.Attributes[1].Value.GetStringValue()) > maxLabelValLen || len(lr.Attributes[2].Key) > maxLabelKeyLen ||
			len(lr.Body.GetStringValue()) > maxLogBodyBytes {
			t.Fatal("unrelated field budget changed")
		}
	}
}
