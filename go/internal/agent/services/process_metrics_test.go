package services

import (
	"context"
	"testing"
	"time"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"go.uber.org/zap"
)

func resourceVersion(resource *resourcepb.Resource) string {
	for _, attr := range resource.GetAttributes() {
		if attr.GetKey() == "service.version" {
			return attr.GetValue().GetStringValue()
		}
	}
	return ""
}

// WDY-4630 B11: an app replaced between two samples was never seen absent, so
// its logs and metrics kept the version it had when its name first appeared.
func TestContainerMetricsCollectorFollowsAReplacedAppVersion(t *testing.T) {
	app := func(version string) []*agentpb.AppContainer {
		return []*agentpb.AppContainer{{AppName: "camera", AppVersion: version, RunningState: agentpb.AppRunningState_RUNNING}}
	}
	client := &mockContainerdClient{containers: app("1.0.0")}
	publisher := &fakeTelemetryPublisher{}
	logs := NewContainerLogManager(zap.NewNop(), publisher)
	collector := newContainerMetricsCollector(client, publisher, logs)

	first := time.Unix(1_000, 0)
	collector.collect(context.Background(), first)
	logs.Publish("camera", ContainerOutput{Stdout: []byte("started\n")})

	client.containers = app("2.0.0")
	second := first.Add(metricsCollectionInterval)
	collector.collect(context.Background(), second)
	logs.Publish("camera", ContainerOutput{Stdout: []byte("started\n")})

	if len(publisher.logReqs) != 2 || len(publisher.metricReqs) != 2 {
		t.Fatalf("published %d log and %d metric exports, want 2 of each", len(publisher.logReqs), len(publisher.metricReqs))
	}
	if got := resourceVersion(publisher.logReqs[0].GetResourceLogs()[0].GetResource()); got != "1.0.0" {
		t.Errorf("logs before the replacement carry version %q, want 1.0.0", got)
	}
	if got := resourceVersion(publisher.logReqs[1].GetResourceLogs()[0].GetResource()); got != "2.0.0" {
		t.Errorf("logs after the replacement carry version %q, want 2.0.0", got)
	}
	replaced := publisher.metricReqs[1].GetResourceMetrics()[0]
	if got := resourceVersion(replaced.GetResource()); got != "2.0.0" {
		t.Errorf("metrics after the replacement carry version %q, want 2.0.0", got)
	}
	// The new container's CPU counter starts again, so its window does too.
	cpu := findMetric(publisher.metricReqs[1], "container.cpu.usage")
	if got := cpu.GetSum().GetDataPoints()[0].GetStartTimeUnixNano(); got != uint64(second.UnixNano()) {
		t.Errorf("CPU window after the replacement starts at %d, want the replacement sample %d", got, second.UnixNano())
	}

	// An unchanged app keeps its window.
	collector.collect(context.Background(), second.Add(metricsCollectionInterval))
	cpu = findMetric(publisher.metricReqs[2], "container.cpu.usage")
	if got := cpu.GetSum().GetDataPoints()[0].GetStartTimeUnixNano(); got != uint64(second.UnixNano()) {
		t.Errorf("CPU window of an unchanged app moved to %d", got)
	}
}
