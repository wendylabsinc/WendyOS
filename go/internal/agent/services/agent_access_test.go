package services

import (
	"bytes"
	"context"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/mtls"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestAgentAccessOverMTLS(t *testing.T) {
	buf, _ := makeTestBuffer(t, 0, 0)
	core := NewTelemetryCore(buf, zap.DebugLevel)
	journal, lines := observer.New(zap.DebugLevel)
	logger := zap.New(zapcore.NewTee(journal, core))
	sub, traces := buf.broadcaster.SubscribeTraces()
	defer buf.broadcaster.UnsubscribeTraces(sub)

	root, issue := newRPCPolicyIssuer(t)
	serverCert, serverKey := issue(2, "server", testMeshDevice.Principal())
	clientID := mustTestDevice(testAssetUUIDB)
	clientCert, clientKey := issue(3, "private-subject", clientID.Principal())
	scope := certs.Scope{TenantUUID: testMeshDevice.Tenant().String()}
	server, err := mtls.NewServer(serverCert, root, serverKey, zap.NewNop(), time.Time{}, scope, interceptor.OrgModeStrict,
		core.AgentAccess(logger, AgentMTLS),
		grpc.ChainStreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			// Let the client establish that this stream is open before the unary calls.
			if err := stream.SendHeader(metadata.MD{}); err != nil {
				return err
			}
			return next(srv, stream)
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	backend := &rpcPolicyBackend{calls: make(map[string]int)}
	agentpb.RegisterWendyContainerServiceServer(server, backend)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(lis) }()
	cfg, err := mtls.NewClientTLSConfigExpectingDevice(clientCert, root, clientKey, zap.NewNop(), testMeshDevice)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := agentpb.NewWendyContainerServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const externalTrace = "abcdef0123456789abcdef0123456789"
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "private-header", "traceparent", "00-"+externalTrace+"-0123456789abcdef-01")
	nextSpan := func() *tracepb.Span {
		t.Helper()
		select {
		case req := <-traces:
			rs := req.ResourceSpans[0]
			if svc, _ := attrString(rs.Resource.Attributes, "service.name"); svc != "wendy-agent" || rs.ScopeSpans[0].Scope.Name != "wendy.agent" {
				t.Fatalf("unexpected trace resource or scope: %v", rs)
			}
			return rs.ScopeSpans[0].Spans[0]
		case <-ctx.Done():
			t.Fatal("timed out waiting for an access span")
			return nil
		}
	}

	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	stream, err := client.WriteChunks(streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := stream.Send(&agentpb.WriteChunksRequest{Data: []byte("private-payload")}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := stream.Header(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.QueryChunks(ctx, &agentpb.QueryChunksRequest{}); err != nil {
		t.Fatal(err)
	}
	unary := nextSpan()
	_, err = client.CreateContainer(ctx, &agentpb.CreateContainerRequest{Cmd: "private-command"})
	if status.Code(err) != codes.PermissionDenied || backend.count("CreateContainer") != 0 {
		t.Fatalf("device policy did not reject the call before the handler: %v", err)
	}
	denied := nextSpan()
	stopStream()
	streaming := nextSpan()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	connection := nextSpan()
	if connection.Name != "wendy.agent.connection" || len(connection.ParentSpanId) != 0 ||
		len(connection.TraceId) != 16 || len(connection.SpanId) != 8 || hex.EncodeToString(connection.TraceId) == externalTrace {
		t.Fatalf("invalid connection span: %v", connection)
	}
	if streaming.StartTimeUnixNano > unary.StartTimeUnixNano || streaming.EndTimeUnixNano < denied.EndTimeUnixNano ||
		connection.StartTimeUnixNano > streaming.StartTimeUnixNano || connection.EndTimeUnixNano < streaming.EndTimeUnixNano {
		t.Fatal("stream and connection spans did not cover the overlapping RPCs")
	}
	for _, tc := range []struct {
		span         *tracepb.Span
		method, code string
	}{
		{unary, "QueryChunks", "OK"},
		{denied, "CreateContainer", "PERMISSION_DENIED"},
		{streaming, "WriteChunks", "CANCELLED"},
	} {
		code, _ := attrString(tc.span.Attributes, "rpc.status_code")
		if tc.span.Name != "wendy.agent.services.v1.WendyContainerService/"+tc.method || code != tc.code ||
			!bytes.Equal(tc.span.ParentSpanId, connection.SpanId) || tc.span.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
			t.Errorf("unexpected %s span: %v", tc.method, tc.span)
		}
	}
	logs := buf.ReadLastN(SignalLogs, 10)
	if len(logs) != 5 || lines.Len() != 5 || len(buf.ReadLastN(SignalTraces, 10)) != 4 {
		t.Fatalf("want open, three RPCs and close, with one span per completion. Logs: %v", logs)
	}
	entries := lines.All()
	for i, span := range []*tracepb.Span{connection, unary, denied, streaming, connection} {
		log := logs[i].(*collogspb.ExportLogsServiceRequest).ResourceLogs[0].ScopeLogs[0].LogRecords[0]
		fields := entries[i].ContextMap()
		if !bytes.Equal(log.TraceId, connection.TraceId) || !bytes.Equal(log.TraceId, span.TraceId) || !bytes.Equal(log.SpanId, span.SpanId) ||
			fields["trace_id"] != hex.EncodeToString(span.TraceId) || fields["span_id"] != hex.EncodeToString(span.SpanId) {
			t.Fatalf("log and span did not correlate: %v, %v", log, span)
		}
		for _, attrs := range [][]*commonpb.KeyValue{log.Attributes, span.Attributes} {
			for k, want := range map[string]string{"audit": "agent_access", "listener": "mtls", "cert_serial": "3", "entity_type": "asset", "entity_id": testAssetUUIDB, "scope": scope.String()} {
				if got, _ := attrString(attrs, k); got != want {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
		}
		if i > 0 && fields["duration_ms"] != float64(span.EndTimeUnixNano-span.StartTimeUnixNano)/1e6 {
			t.Errorf("audit duration differs from span: %v, %v", fields, span)
		}
		data := log.String() + span.String()
		if strings.Contains(data, "private-") || strings.Contains(data, externalTrace) {
			t.Fatal("audit record contains private caller data")
		}
	}
}

func TestAgentAccessLogTail(t *testing.T) {
	for _, origin := range []string{"disk", "memory"} {
		t.Run(origin, func(t *testing.T) {
			buf, _ := makeTestBuffer(t, 0, 0)
			core := NewTelemetryCore(buf, zap.DebugLevel)
			logger := zap.New(core)
			logger.Info("before the reader connected")
			var history *TelemetryBuffer
			if origin == "disk" {
				history = buf
			}
			conn := newTelemetryTestConn(t, func(s *grpc.Server) {
				agentpbv2.RegisterWendyTimeSyncServiceServer(s, NewTimeSyncService(logger, nil))
				agentpb.RegisterWendyTelemetryServiceServer(s, NewTelemetryService(logger, buf.broadcaster, history))
				agentpbv2.RegisterWendyTelemetryServiceServer(s, NewTelemetryServiceV2(logger, buf.broadcaster, history))
			}, core.AgentAccess(logger, AgentAdmin))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sub, traces := buf.broadcaster.SubscribeTraces()
			defer buf.broadcaster.UnsubscribeTraces(sub)
			waitForAudit := func() {
				t.Helper()
				select {
				case <-traces:
				case <-ctx.Done():
					t.Fatal("timed out waiting for the RPC completion record")
				}
			}
			if _, err := agentpbv2.NewWendyTimeSyncServiceClient(conn).GetClock(ctx, &agentpbv2.GetClockRequest{}); err != nil {
				t.Fatal(err)
			}
			waitForAudit()
			n := int32(1)
			v1, err := agentpb.NewWendyTelemetryServiceClient(conn).StreamLogs(ctx, &agentpb.StreamLogsRequest{NoFollow: true, LastN: &n})
			if err != nil {
				t.Fatal(err)
			}
			first, err := v1.Recv()
			if err != nil || firstLogBody(first.Logs) != "before the reader connected" {
				t.Fatalf("reader setup displaced the last log: %v, %v", first, err)
			}
			waitForAudit()
			// A second tail on this connection can still see the previous RPC.
			n = 2
			v2, err := agentpbv2.NewWendyTelemetryServiceClient(conn).StreamLogs(ctx, &agentpbv2.StreamLogsRequest{NoFollow: true, LastN: &n})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"before the reader connected", "audit: agent RPC completed"} {
				second, err := v2.Recv()
				if err != nil || firstLogBody(second.Logs) != want {
					t.Fatalf("want %q, got %v, %v", want, second, err)
				}
			}
		})
	}
}

func TestAgentAccessTrustedKeyAndServerError(t *testing.T) {
	pub := &fakeTelemetryPublisher{}
	core := NewTelemetryCore(pub, zap.DebugLevel)
	h := &agentAccess{logger: zap.New(core), core: core, listener: AgentTrustedKey}
	cert := certWithURN(t, "urn:wendy:org:123:user:untrusted-claim")
	ctx := h.TagConn(ctxWithPeerCert(cert), &stats.ConnTagInfo{})
	ctx = h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/example.Service/Run"})
	start := time.Now()
	h.HandleRPC(ctx, &stats.End{BeginTime: start, EndTime: start.Add(1500 * time.Microsecond), Error: status.Error(codes.Internal, "private-error")})
	log := pub.logReqs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	span := pub.traceReqs[0].ResourceSpans[0].ScopeSpans[0].Spans[0]
	if span.GetStatus().GetCode() != tracepb.Status_STATUS_CODE_ERROR || span.EndTimeUnixNano-span.StartTimeUnixNano != 1500000 {
		t.Fatalf("bad error span: %v", span)
	}
	for _, attrs := range [][]*commonpb.KeyValue{log.Attributes, span.Attributes} {
		if fp, _ := attrString(attrs, "fingerprint"); fp != trustedkeys.Fingerprint(cert.RawSubjectPublicKeyInfo) {
			t.Fatalf("missing trusted key fingerprint: %v", attrs)
		}
		if code, _ := attrString(attrs, "error.type"); code != "INTERNAL" {
			t.Fatalf("missing server error category: %v", attrs)
		}
	}
	for _, private := range []string{"private-error", "untrusted-claim", "cert_serial", "entity_type", "scope"} {
		if strings.Contains(log.String()+span.String(), private) {
			t.Fatalf("unexpected data in trusted-key audit: %s", private)
		}
	}
}
