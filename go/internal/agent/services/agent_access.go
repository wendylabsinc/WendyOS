package services

import (
	"bytes"
	"context"
	"crypto/rand"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/interceptor"
	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.opentelemetry.io/otel/trace"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"go.uber.org/zap"
	codepb "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

// AgentListener identifies the server that accepted a connection. In particular,
// a trusted-key listener verifies a public key, not the claims in its certificate.
type AgentListener string

const (
	AgentMTLS       AgentListener = "mtls"
	AgentMeshMTLS   AgentListener = "mesh_mtls"
	AgentTrustedKey AgentListener = "trusted_key"
	AgentPlaintext  AgentListener = "plaintext"
	AgentAdmin      AgentListener = "admin_socket"
	AgentSensorRead AgentListener = "sensor_read_socket"
)

// AgentAccess observes the gRPC transport outside the interceptor chain so
// refused calls are visible without changing the order of authorization checks.
// The logger already tees into this core. Only spans need publishing separately.
func (c *TelemetryCore) AgentAccess(logger *zap.Logger, listener AgentListener) grpc.ServerOption {
	return grpc.StatsHandler(&agentAccess{logger: logger, core: c, listener: listener})
}

type agentAccess struct {
	logger   *zap.Logger
	core     *TelemetryCore
	listener AgentListener
}

type accessConnKey struct{}
type accessMethodKey struct{}

// The connection context is shared by concurrent RPCs. Keep it immutable,
// including when a handler finishes after the transport has closed.
type accessConn struct {
	start   time.Time
	traceID trace.TraceID
	spanID  trace.SpanID
	fields  []zap.Field
}

// A bounded log tail should not be filled by its own connection opening and
// the CLI's successful version and clock probes. TelemetryCore emits one log
// per batch. Leave other calls, readers, live delivery and storage untouched.
func (conn *accessConn) isReaderSetup(batch *collogspb.ExportLogsServiceRequest) bool {
	if conn == nil || len(batch.GetResourceLogs()) != 1 || len(batch.ResourceLogs[0].GetScopeLogs()) != 1 {
		return false
	}
	records := batch.ResourceLogs[0].ScopeLogs[0].GetLogRecords()
	if len(records) != 1 || !bytes.Equal(records[0].GetTraceId(), conn.traceID[:]) {
		return false
	}
	if bytes.Equal(records[0].SpanId, conn.spanID[:]) {
		return true
	}
	var probe, ok bool
	for _, attr := range records[0].Attributes {
		switch attr.GetKey() {
		case "rpc.method":
			method := "/" + attr.GetValue().GetStringValue()
			probe = method == agentpb.WendyAgentService_GetAgentVersion_FullMethodName || method == agentpbv2.WendyTimeSyncService_GetClock_FullMethodName
		case "rpc.status_code":
			ok = attr.GetValue().GetStringValue() == "OK"
		}
	}
	return probe && ok
}

func (a *agentAccess) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	conn := &accessConn{start: time.Now()}
	rand.Read(conn.traceID[:])
	rand.Read(conn.spanID[:])
	conn.fields = append([]zap.Field{
		zap.String("audit", "agent_access"),
		zap.String("listener", string(a.listener)),
	}, clientAuditFields(ctx, a.listener == AgentTrustedKey)...)
	return context.WithValue(ctx, accessConnKey{}, conn)
}

func (a *agentAccess) HandleConn(ctx context.Context, event stats.ConnStats) {
	conn := ctx.Value(accessConnKey{}).(*accessConn)
	switch event.(type) {
	case *stats.ConnBegin:
		a.logger.Info("audit: agent connection opened", append([]zap.Field{
			zap.Stringer("trace_id", conn.traceID), zap.Stringer("span_id", conn.spanID),
		}, conn.fields...)...)
	case *stats.ConnEnd:
		a.finish(conn, conn.start, time.Now(), "", codes.OK)
	}
}

func (*agentAccess) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	return context.WithValue(ctx, accessMethodKey{}, strings.TrimPrefix(info.FullMethodName, "/"))
}

func (a *agentAccess) HandleRPC(ctx context.Context, event stats.RPCStats) {
	// gRPC emits End once per registered call, including an entire streaming
	// RPC. Ignore metadata, individual frames and free-form error messages.
	end, ok := event.(*stats.End)
	if !ok {
		return
	}
	conn := ctx.Value(accessConnKey{}).(*accessConn)
	method := ctx.Value(accessMethodKey{}).(string)
	a.finish(conn, end.BeginTime, end.EndTime, method, status.Code(end.Error))
}

func (a *agentAccess) finish(conn *accessConn, start, end time.Time, method string, code codes.Code) {
	// Devices can set their wall clock during a connection. Derive both
	// signals from the same monotonic elapsed time, even across a clock step.
	elapsed := end.Sub(start)
	fields := make([]zap.Field, 0, len(conn.fields)+7)
	fields = append(fields, conn.fields...)
	fields = append(fields, zap.Float64("duration_ms", float64(elapsed)/float64(time.Millisecond)))
	message := "audit: agent connection closed"
	id := conn.spanID
	span := &tracepb.Span{
		Name:              "wendy.agent.connection",
		TraceId:           conn.traceID[:],
		Flags:             uint32(trace.FlagsSampled),
		Kind:              tracepb.Span_SPAN_KIND_SERVER,
		StartTimeUnixNano: uint64(start.UnixNano()),
		EndTimeUnixNano:   uint64(start.UnixNano()) + uint64(elapsed),
	}
	if method != "" {
		message = "audit: agent RPC completed"
		rand.Read(id[:])
		span.Name = method
		span.ParentSpanId = conn.spanID[:]
		name := codepb.Code(code).String()
		fields = append(fields,
			zap.String("rpc.system.name", "grpc"),
			zap.String("rpc.method", method),
			zap.String("rpc.status_code", name),
		)
		// In OpenTelemetry a cancellation or policy refusal retains its
		// gRPC status without being counted as a server fault.
		switch code {
		case codes.Unknown, codes.DeadlineExceeded, codes.Unimplemented, codes.Internal, codes.Unavailable, codes.DataLoss:
			span.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
			fields = append(fields, zap.String("error.type", name))
		}
	}
	span.SpanId = id[:]
	span.Attributes = make([]*commonpb.KeyValue, 0, len(fields))
	for _, field := range fields {
		span.Attributes = append(span.Attributes, fieldToKeyValue(field))
	}
	a.logger.Info(message, append(fields, zap.Stringer("trace_id", conn.traceID), zap.Stringer("span_id", id))...)
	a.core.broadcaster.PublishTraces(&coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: a.core.resource,
			ScopeSpans: []*tracepb.ScopeSpans{{
				Scope: &commonpb.InstrumentationScope{Name: "wendy.agent"},
				Spans: []*tracepb.Span{span},
			}},
		}},
	})
}

// ClientAuditFields extracts best-effort caller identity from the transport.
// Never record certificate subjects, raw certificates or request metadata.
func ClientAuditFields(ctx context.Context) []zap.Field {
	_, trustedKey := interceptor.TrustedKeyCaller(ctx)
	return clientAuditFields(ctx, trustedKey)
}

func clientAuditFields(ctx context.Context, trustedKey bool) []zap.Field {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil
	}
	var fields []zap.Field
	if p.Addr != nil && p.Addr.Network() != "unix" {
		fields = append(fields, zap.String("remote", p.Addr.String()))
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return fields
	}
	cert := tlsInfo.State.PeerCertificates[0]
	if trustedKey {
		return append(fields, zap.String("fingerprint", trustedkeys.Fingerprint(cert.RawSubjectPublicKeyInfo)))
	}
	if cert.SerialNumber != nil {
		fields = append(fields, zap.String("cert_serial", cert.SerialNumber.String()))
	}
	if ident, found, err := certs.IdentityFromCert(cert); err == nil && found {
		fields = append(fields,
			zap.String("scope", ident.Scope().String()),
			zap.String("entity_type", ident.EntityType),
			zap.String("entity_id", ident.EntityID),
		)
	}
	return fields
}
