package services

import (
	"context"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

const metricsCollectionInterval = 15 * time.Second

// CollectContainerMetrics periodically samples CPU and memory for all running
// Wendy-managed containers and publishes OTel metrics. When logManager is non-nil,
// it registers each container so that stdout/stderr logs carry full resource attrs.
func CollectContainerMetrics(
	ctx context.Context,
	client ContainerdClient,
	broadcaster TelemetryPublisher,
	logManager *ContainerLogManager,
) {
	collector := newContainerMetricsCollector(client, broadcaster, logManager)
	collector.collect(ctx, time.Now())
	ticker := time.NewTicker(metricsCollectionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case t := <-ticker.C:
			collector.collect(ctx, t)
		}
	}
}

// containerMetricsCollector keeps each app's resource and measurement start
// between samples, so they are not rebuilt on every tick.
type containerMetricsCollector struct {
	client      ContainerdClient
	broadcaster TelemetryPublisher
	logManager  *ContainerLogManager
	resources   map[string]*resourcepb.Resource
	versions    map[string]string
	startTimes  map[string]time.Time
}

func newContainerMetricsCollector(client ContainerdClient, broadcaster TelemetryPublisher, logManager *ContainerLogManager) *containerMetricsCollector {
	return &containerMetricsCollector{
		client:      client,
		broadcaster: broadcaster,
		logManager:  logManager,
		resources:   make(map[string]*resourcepb.Resource),
		versions:    make(map[string]string),
		startTimes:  make(map[string]time.Time),
	}
}

func (c *containerMetricsCollector) collect(ctx context.Context, t time.Time) {
	containers, err := c.client.ListContainers(ctx)
	if err != nil {
		return
	}
	active := make(map[string]bool, len(containers))
	for _, app := range containers {
		appName := app.GetAppName()
		active[appName] = true

		// A new version is a new container even when the app was never seen
		// absent between two samples: its resource and CPU window start again.
		version := app.GetAppVersion()
		if _, seen := c.startTimes[appName]; !seen || c.versions[appName] != version {
			c.startTimes[appName] = t
			c.versions[appName] = version
			c.resources[appName] = containerResource(appName, version)
			if c.logManager != nil {
				c.logManager.RegisterApp(appName, version)
			}
		}

		if app.GetRunningState() != agentpb.AppRunningState_RUNNING {
			continue
		}
		m, err := c.client.GetContainerMetrics(ctx, appName)
		if err != nil {
			continue
		}
		publishProcessMetrics(c.broadcaster, c.resources[appName], "wendy.container",
			"container.cpu.usage", "container.memory.usage",
			m.UserCPUNanos, m.SysCPUNanos, m.MemBytes, c.startTimes[appName], t)
	}
	// Evict caches for containers that no longer exist.
	for name := range c.startTimes {
		if !active[name] {
			delete(c.startTimes, name)
			delete(c.versions, name)
			delete(c.resources, name)
		}
	}
}

// containerResource builds the standard OTel resource for a Wendy container app.
func containerResource(appName, version string) *resourcepb.Resource {
	attrs := []*commonpb.KeyValue{
		stringKV("service.name", appName),
		stringKV("service.namespace", "wendy"),
	}
	if version != "" {
		attrs = append(attrs, stringKV("service.version", version))
	}
	if h := resolveHostname(); h != "" {
		attrs = append(attrs, stringKV("service.instance.id", h))
	}
	return &resourcepb.Resource{Attributes: attrs}
}

// publishProcessMetrics emits one OTel metrics export with cpu.time (user+system)
// and memory.usage for the given resource and instrumentation scope.
// cpuMetric must be a Sum/monotonic metric name; memMetric a Gauge.
// startTime is the start of the cumulative measurement window (required by OTel for Sum metrics).
func publishProcessMetrics(
	broadcaster TelemetryPublisher,
	resource *resourcepb.Resource,
	scope, cpuMetric, memMetric string,
	userCPUNanos, sysCPUNanos, memBytes int64,
	startTime, t time.Time,
) {
	nowNano := uint64(t.UnixNano())
	startNano := uint64(startTime.UnixNano())
	broadcaster.PublishMetrics(&colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{
			{
				Resource: resource,
				ScopeMetrics: []*metricspb.ScopeMetrics{
					{
						Scope: &commonpb.InstrumentationScope{Name: scope},
						Metrics: []*metricspb.Metric{
							{
								Name: cpuMetric,
								Unit: "s",
								Data: &metricspb.Metric_Sum{
									Sum: &metricspb.Sum{
										IsMonotonic:            true,
										AggregationTemporality: metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE,
										DataPoints: []*metricspb.NumberDataPoint{
											{
												Attributes:        []*commonpb.KeyValue{stringKV("cpu.mode", "user")},
												StartTimeUnixNano: startNano,
												TimeUnixNano:      nowNano,
												Value:             &metricspb.NumberDataPoint_AsDouble{AsDouble: float64(userCPUNanos) / 1e9},
											},
											{
												Attributes:        []*commonpb.KeyValue{stringKV("cpu.mode", "system")},
												StartTimeUnixNano: startNano,
												TimeUnixNano:      nowNano,
												Value:             &metricspb.NumberDataPoint_AsDouble{AsDouble: float64(sysCPUNanos) / 1e9},
											},
										},
									},
								},
							},
							{
								Name: memMetric,
								Unit: "By",
								Data: &metricspb.Metric_Gauge{
									Gauge: &metricspb.Gauge{
										DataPoints: []*metricspb.NumberDataPoint{
											{
												TimeUnixNano: nowNano,
												Value:        &metricspb.NumberDataPoint_AsInt{AsInt: memBytes},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	})
}
