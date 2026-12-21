package services

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
)

// normalizeCloudHost ensures host has a port component, defaulting to :443.
func normalizeCloudHost(host string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(host, "443")
}

const (
	cloudFlusherMaxBackoff = 60 * time.Second
	// cloudFlusherFramesPerPass bounds how many buffered OTLP frames a single
	// flush pass combines in a single Export RPC per signal.
	cloudFlusherFramesPerPass = 500
)

// CloudFlusher reads buffered OTLP frames from TelemetryBuffer via ReadFromCursor
// and re-exports them to Wendy Data or an explicitly configured collector's routes
// (Logs/Metrics/Trace Service Export) over mTLS gRPC. PII/size guards are
// applied per frame before export. Identity is derived server-side from the
// client certificate.
type CloudFlusher struct {
	logger          *zap.Logger
	buffer          *TelemetryBuffer
	provisioningSvc *ProvisioningService // nil in tests
	owner           string               // hosted device and destination for the current pass
}

// NewCloudFlusher creates a CloudFlusher for tests. The explicit org/asset ID
// parameters are preserved for compatibility with existing callers, but the
// flusher does not store them on the struct. They are ignored entirely because
// device identity is derived from the mTLS client certificate.
func NewCloudFlusher(logger *zap.Logger, buffer *TelemetryBuffer, orgID, assetID int32) *CloudFlusher {
	return &CloudFlusher{
		logger: logger,
		buffer: buffer,
	}
}

// NewCloudFlusherWithProvisioning creates a CloudFlusher that reads cloud
// credentials and IDs from the ProvisioningService at startup.
func NewCloudFlusherWithProvisioning(logger *zap.Logger, buffer *TelemetryBuffer, provisioningSvc *ProvisioningService) *CloudFlusher {
	return &CloudFlusher{
		logger:          logger,
		buffer:          buffer,
		provisioningSvc: provisioningSvc,
	}
}

// Run waits for enrollment. An explicit collector takes precedence over hosted
// Wendy Data. Setting the variable to an empty string or "off" keeps data local.
func (f *CloudFlusher) Run(ctx context.Context) {
	raw, configured := os.LookupEnv("WENDY_TELEMETRY_URL")
	override, err := telemetryCloudEndpoint(raw)
	if err != nil {
		f.stopHostedExport()
		f.logger.Warn("cloud flusher: invalid WENDY_TELEMETRY_URL", zap.Error(err))
		return
	}
	if configured && override == "" {
		f.stopHostedExport()
		f.logger.Info("cloud flusher: WENDY_TELEMETRY_URL explicitly disables telemetry uploads")
		return
	}
	if f.provisioningSvc == nil {
		return
	}

	// NOTE: ProvisioningService stores the private key as []byte (zeroed on rotation).
	// Certs are re-fetched per dial so the keyData []byte copy is scoped to each
	// connection attempt and zeroed by dial on return, minimising the key-material
	// window. Crash dumps should be disabled on the device for defence-in-depth
	// (ulimit -c 0 / RLIMIT_CORE=0).

	attempt := 0
	var lastEndpoint string
	paused := false
	for ctx.Err() == nil {
		cloud, _, _, enrolled := f.provisioningSvc.ProvisioningInfo()
		if !enrolled {
			if !paused {
				f.stopHostedExport()
				paused = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}

		paused = false
		certPEM, chainPEM, keyData := f.provisioningSvc.ProvisioningCerts()
		endpoint := override
		if endpoint == "" {
			endpoint, f.owner, err = hostedTelemetryEndpoint(cloud, certPEM)
			if err != nil {
				clear(keyData)
				f.stopHostedExport()
				f.logger.Info("cloud flusher: keeping telemetry local", zap.Error(err))
				return
			}
		}
		if endpoint != lastEndpoint {
			f.logger.Info("cloud flusher: exporting telemetry", zap.String("endpoint", endpoint))
			lastEndpoint = endpoint
		}
		conn, err := f.dial(ctx, endpoint, certPEM, chainPEM, keyData)
		if err != nil {
			f.logger.Warn("cloud flusher: dial failed", zap.Error(err))
			f.sleep(ctx, attempt)
			attempt++
			continue
		}

		delay, err := f.runOnce(ctx,
			collogspb.NewLogsServiceClient(conn),
			colmetricspb.NewMetricsServiceClient(conn),
			coltracepb.NewTraceServiceClient(conn),
		)
		conn.Close()

		if err != nil {
			f.logger.Warn("cloud flusher: flush failed", zap.String("endpoint", endpoint), zap.Error(err))
			f.sleep(ctx, attempt)
			if attempt < 6 { // 2^6 = 64s > 60s cap; further increments have no effect
				attempt++
			}
		} else {
			attempt = 0
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
	}
}

// A later opt-in must not replay records collected while uploads were off.
// Keep explicit collectors' existing unscoped cursor behavior unchanged.
func (f *CloudFlusher) stopHostedExport() {
	for _, sig := range []SignalType{SignalLogs, SignalMetrics, SignalTraces} {
		cursor := f.buffer.LoadCursor(sig)
		if cursor.Owner == "" {
			continue
		}
		cursor.Owner = ""
		if err := f.buffer.SaveCursor(sig, cursor); err != nil {
			f.logger.Warn("cloud flusher: could not clear hosted cursor", zap.Error(err))
		}
	}
}

func (f *CloudFlusher) sleep(ctx context.Context, attempt int) {
	backoff := time.Duration(math.Min(
		float64(time.Second)*math.Pow(2, float64(attempt)),
		float64(cloudFlusherMaxBackoff),
	))
	select {
	case <-time.After(backoff):
	case <-ctx.Done():
	}
}

// dial establishes a TLS 1.3 gRPC connection. keyData is zeroed on return as
// best-effort protection; crypto/tls may retain additional internal copies.
func (f *CloudFlusher) dial(ctx context.Context, host, certPEM, chainPEM string, keyData []byte) (*grpc.ClientConn, error) {
	defer clear(keyData)
	return cloudrelay.DialCloud(normalizeCloudHost(host), certPEM, chainPEM, keyData)
}

// A hosted collector waits for durable storage before acknowledging an RPC.
// Flush the signals independently so a slow or failed one cannot prevent the
// others from committing. Each pass has at most three bounded requests in flight.
func (f *CloudFlusher) runOnce(ctx context.Context, logs collogspb.LogsServiceClient, metrics colmetricspb.MetricsServiceClient, traces coltracepb.TraceServiceClient) (time.Duration, error) {
	const retry = 2 * time.Second
	if f.buffer == nil {
		return retry, nil
	}
	var wg sync.WaitGroup
	var moreLogs, moreMetrics, moreTraces bool
	var logErr, metricErr, traceErr error
	wg.Go(func() {
		moreLogs, logErr = f.flushSignal(ctx, SignalLogs, func(ctx context.Context, msg proto.Message) (int64, error) {
			req := msg.(*collogspb.ExportLogsServiceRequest)
			sanitizeLogs(req)
			resp, err := logs.Export(ctx, req)
			return resp.GetPartialSuccess().GetRejectedLogRecords(), err
		})
	})
	wg.Go(func() {
		moreMetrics, metricErr = f.flushSignal(ctx, SignalMetrics, func(ctx context.Context, msg proto.Message) (int64, error) {
			req := msg.(*colmetricspb.ExportMetricsServiceRequest)
			sanitizeMetrics(req)
			resp, err := metrics.Export(ctx, req)
			return resp.GetPartialSuccess().GetRejectedDataPoints(), err
		})
	})
	wg.Go(func() {
		moreTraces, traceErr = f.flushSignal(ctx, SignalTraces, func(ctx context.Context, msg proto.Message) (int64, error) {
			req := msg.(*coltracepb.ExportTraceServiceRequest)
			sanitizeTraces(req)
			resp, err := traces.Export(ctx, req)
			return resp.GetPartialSuccess().GetRejectedSpans(), err
		})
	})
	wg.Wait()
	// Hosted ingest commits a separate object per signal and day. Coalesce
	// routine traffic for the hourly indexer, but promptly drain a backlog.
	// Explicit collectors retain their existing polling interval.
	delay := retry
	if f.owner != "" && !moreLogs && !moreMetrics && !moreTraces {
		delay = time.Minute
	}
	return delay, errors.Join(logErr, metricErr, traceErr)
}

// An OTLP request consists of repeated resource groups. Merge whole groups
// in capture order, then commit the exact disk position on acknowledgement.
func (f *CloudFlusher) flushSignal(ctx context.Context, sig SignalType, export func(context.Context, proto.Message) (int64, error)) (bool, error) {
	cursor, err := f.buffer.exportCursor(sig, f.owner)
	if err != nil {
		return false, fmt.Errorf("cloud flusher: initialize %s cursor: %w", sig, err)
	}
	msgs, next, err := f.buffer.ReadFromCursor(sig, cursor, cloudFlusherFramesPerPass)
	if err != nil {
		return false, fmt.Errorf("cloud flusher: read %s from cursor: %w", sig, err)
	}
	if len(msgs) == 0 {
		return false, nil
	}
	more := f.buffer.hasPendingFrames(sig, next)
	batch := msgs[0]
	for _, msg := range msgs[1:] {
		proto.Merge(batch, msg)
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rejected, err := export(callCtx, batch)
	if err != nil {
		return false, fmt.Errorf("cloud flusher: export %s: %w", sig, telemetryExportError(err, string(sig)))
	}
	if rejected > 0 {
		f.logger.Warn("cloud flusher: collector rejected records", zap.String("signal", string(sig)), zap.Int64("rejected", rejected))
	}
	if err := f.buffer.SaveCursor(sig, next); err != nil {
		return false, fmt.Errorf("cloud flusher: save %s cursor: %w", sig, err)
	}
	return more, nil
}

// Only known hosted enrollment realms have an automatic Data destination.
// Neither the relay address nor a campaign-supplied host can redirect logs.
func hostedTelemetryEndpoint(cloud, certPEM string) (endpoint, owner string, err error) {
	var domain string
	switch normalizeCloudHost(strings.TrimSuffix(strings.TrimPrefix(cloud, "https://"), "/")) {
	case "api.wendy.dev:443":
		domain = "data.wendy.dev"
	case "api.dev.wendy.sh:443", "api.dev.wendy.dev:443":
		domain = "data.wendy.sh"
	default:
		return "", "", errors.New("set WENDY_TELEMETRY_URL to export from a custom Cloud deployment")
	}
	device, err := hostedDevice(certPEM)
	if err != nil {
		return "", "", err
	}
	endpoint = hostedIngestLabel(device) + ".ingest." + domain + ":443"
	return endpoint, endpoint + "/" + device.Principal, nil
}

func telemetryCloudEndpoint(endpoint string) (string, error) {
	if endpoint == "" || endpoint == "off" {
		return "", nil
	}
	return cloudrelay.DeviceEndpoint("", endpoint)
}

func telemetryExportError(err error, signal string) error {
	if status.Code(err) == codes.Unimplemented {
		return fmt.Errorf("Telemetry endpoint does not expose the OpenTelemetry %s Export service; verify the collector deployment or WENDY_TELEMETRY_URL: %w", signal, err)
	}
	return err
}
