package services

import (
	"strings"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

const (
	// PII / payload size guards applied to OTLP records before cloud export.
	maxLogBodyBytes    = 65536 // 64 KiB — prevents oversized payloads
	maxFatalStackBytes = 16 * 1024
	maxLabelKeyLen     = 256
	maxLabelValLen     = 1024
	maxLabels          = 64
)

// sensitiveLabelDenyList contains substrings that, when found in an attribute
// key (case-insensitive), indicate the value may contain credentials or PII.
// Such attributes are dropped before export to prevent accidental exposure.
var sensitiveLabelDenyList = []string{
	"password", "passwd", "secret", "token", "authorization",
	"api_key", "apikey", "private_key", "credential", "auth",
	"cookie", "session",
}

// isSensitiveLabelKey reports whether key contains a deny-listed substring.
func isSensitiveLabelKey(key string) bool {
	lower := strings.ToLower(key)
	for _, denied := range sensitiveLabelDenyList {
		if strings.Contains(lower, denied) {
			return true
		}
	}
	return false
}

// A partial UTF-8 rune makes the whole OTLP batch impossible to marshal.
func telemetryPrefix(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// sanitizeAttributes returns a new attribute slice with deny-listed keys
// removed, keys and string values truncated, and the total count capped at
// maxLabels. The input slice and its elements are not modified.
func sanitizeAttributes(attrs []*commonpb.KeyValue) []*commonpb.KeyValue {
	return sanitizeRecordAttributes(attrs, false)
}

// A stack trace can span dozens of frames. Allow the larger budget only
// for one standard exception.stacktrace string on a fatal log record.
func sanitizeRecordAttributes(attrs []*commonpb.KeyValue, fatal bool) []*commonpb.KeyValue {
	if len(attrs) == 0 {
		return attrs
	}
	out := make([]*commonpb.KeyValue, 0, min(len(attrs), maxLabels))
	for _, attr := range attrs {
		if len(out) >= maxLabels {
			break
		}
		k := attr.GetKey()
		if isSensitiveLabelKey(k) {
			continue
		}
		k = telemetryPrefix(k, maxLabelKeyLen)
		v := attr.GetValue()
		s := v.GetStringValue()
		if fatal && k == "exception.stacktrace" {
			fatal = false
			if len(s) > maxFatalStackBytes {
				const marker = "\n[truncated]"
				s = telemetryPrefix(s, maxFatalStackBytes-len(marker)) + marker
				v = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
			}
		} else if len(s) > maxLabelValLen {
			v = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: telemetryPrefix(s, maxLabelValLen)}}
		}
		out = append(out, &commonpb.KeyValue{Key: k, Value: v})
	}
	return out
}

// Prefer the wire severity number. Some SDKs only populate severity_text.
func fatalLog(lr *logspb.LogRecord) bool {
	if level := lr.GetSeverityNumber(); level != logspb.SeverityNumber_SEVERITY_NUMBER_UNSPECIFIED {
		return level >= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL && level <= logspb.SeverityNumber_SEVERITY_NUMBER_FATAL4
	}
	switch strings.ToUpper(lr.GetSeverityText()) {
	case "FATAL", "FATAL2", "FATAL3", "FATAL4":
		return true
	}
	return false
}

// sanitizeLogs scrubs resource and log-record attributes and truncates oversized
// log bodies, mutating req in place.
func sanitizeLogs(req *collogspb.ExportLogsServiceRequest) {
	if req == nil {
		return
	}
	for _, rl := range req.GetResourceLogs() {
		if res := rl.GetResource(); res != nil {
			res.Attributes = sanitizeAttributes(res.GetAttributes())
		}
		for _, sl := range rl.GetScopeLogs() {
			for _, lr := range sl.GetLogRecords() {
				lr.Attributes = sanitizeRecordAttributes(lr.GetAttributes(), fatalLog(lr))
				if body := lr.GetBody(); body != nil {
					if s := body.GetStringValue(); len(s) > maxLogBodyBytes {
						lr.Body = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: telemetryPrefix(s, maxLogBodyBytes)}}
					}
				}
			}
		}
	}
}

// sanitizeMetrics scrubs resource attributes and every data-point's attributes
// across all metric data types, mutating req in place.
func sanitizeMetrics(req *colmetricspb.ExportMetricsServiceRequest) {
	if req == nil {
		return
	}
	for _, rm := range req.GetResourceMetrics() {
		if res := rm.GetResource(); res != nil {
			res.Attributes = sanitizeAttributes(res.GetAttributes())
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				sanitizeMetricDataPoints(m)
			}
		}
	}
}

// sanitizeMetricDataPoints scrubs the attributes on each data point of m,
// dispatching on the metric's data type.
func sanitizeMetricDataPoints(m *metricspb.Metric) {
	switch data := m.GetData().(type) {
	case *metricspb.Metric_Gauge:
		for _, dp := range data.Gauge.GetDataPoints() {
			dp.Attributes = sanitizeAttributes(dp.GetAttributes())
		}
	case *metricspb.Metric_Sum:
		for _, dp := range data.Sum.GetDataPoints() {
			dp.Attributes = sanitizeAttributes(dp.GetAttributes())
		}
	case *metricspb.Metric_Histogram:
		for _, dp := range data.Histogram.GetDataPoints() {
			dp.Attributes = sanitizeAttributes(dp.GetAttributes())
		}
	case *metricspb.Metric_ExponentialHistogram:
		for _, dp := range data.ExponentialHistogram.GetDataPoints() {
			dp.Attributes = sanitizeAttributes(dp.GetAttributes())
		}
	case *metricspb.Metric_Summary:
		for _, dp := range data.Summary.GetDataPoints() {
			dp.Attributes = sanitizeAttributes(dp.GetAttributes())
		}
	}
}

// sanitizeTraces scrubs resource, span, span-event, and span-link attributes,
// mutating req in place.
func sanitizeTraces(req *coltracepb.ExportTraceServiceRequest) {
	if req == nil {
		return
	}
	for _, rs := range req.GetResourceSpans() {
		if res := rs.GetResource(); res != nil {
			res.Attributes = sanitizeAttributes(res.GetAttributes())
		}
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				sp.Attributes = sanitizeAttributes(sp.GetAttributes())
				for _, ev := range sp.GetEvents() {
					ev.Attributes = sanitizeAttributes(ev.GetAttributes())
				}
				for _, ln := range sp.GetLinks() {
					ln.Attributes = sanitizeAttributes(ln.GetAttributes())
				}
			}
		}
	}
}
