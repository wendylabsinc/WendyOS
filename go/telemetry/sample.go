// Package telemetry samples device resources over caller-owned services.
package telemetry

import (
	"context"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Sample is a normalized snapshot used to compute CPU% from deltas.
type Sample struct {
	Storage      *agentpb.DiskPartition
	Host         *agentpb.HostStats
	CPUTime      map[string]uint64 // container ID -> cumulative cpu nanos
	Memory       map[string]int64  // container ID -> memory bytes
	TakenAtNanos int64
}

func NewSample(resp *agentpb.GetResourceStatsResponse, atNanos int64) Sample {
	s := Sample{
		Host:         resp.GetHost(),
		CPUTime:      make(map[string]uint64),
		Memory:       make(map[string]int64),
		TakenAtNanos: atNanos,
	}
	for _, c := range resp.GetContainers() {
		s.CPUTime[c.GetAppName()] = c.GetCpuUsageNanos()
		s.Memory[c.GetAppName()] = c.GetMemoryBytes()
	}
	return s
}

// HostCPUPercent returns busy CPU percentage (0-100) across the whole machine,
// computed from the idle/total jiffy deltas between two samples.
func HostCPUPercent(prev, cur Sample) float64 {
	if prev.Host == nil || cur.Host == nil {
		return 0
	}
	totalΔ := int64(cur.Host.GetCpuTotalJiffies()) - int64(prev.Host.GetCpuTotalJiffies())
	idleΔ := int64(cur.Host.GetCpuIdleJiffies()) - int64(prev.Host.GetCpuIdleJiffies())
	if totalΔ <= 0 {
		return 0
	}
	busy := (1 - float64(idleΔ)/float64(totalΔ)) * 100
	if busy < 0 {
		return 0
	}
	return busy
}

// ContainerCPUPercent returns a container's CPU usage as a percentage of the
// whole machine (0-100 across all cores), from the CPU-nanos delta over elapsed
// wall time. cpuCount normalizes to "share of total machine".
func ContainerCPUPercent(prev, cur Sample, id string, cpuCount uint32) float64 {
	wallΔ := cur.TakenAtNanos - prev.TakenAtNanos
	if wallΔ <= 0 || cpuCount == 0 {
		return 0
	}
	prevNanos, ok := prev.CPUTime[id]
	if !ok {
		return 0
	}
	curNanos := cur.CPUTime[id]
	if curNanos < prevNanos {
		return 0 // counter reset / container restarted
	}
	pct := float64(curNanos-prevNanos) / (float64(wallΔ) * float64(cpuCount)) * 100
	if pct < 0 {
		return 0
	}
	return pct
}

// Row is one display row (app, group header, or service subrow).
type Row struct {
	Name          string // app ID; "" for subrows
	Service       string
	CPUPercent    float64
	MemoryBytes   int64
	State         agentpb.AppRunningState
	HasCPU        bool
	IsGroupHeader bool
	IsSubrow      bool
}

// Rows groups containers by app (mirroring buildDashboardRows) with CPU%
// and memory columns. Top-level apps are sorted by the active key descending;
// service subrows stay under their group header.
func Rows(containers []*agentpb.AppContainer, cpuByID map[string]float64, memByID map[string]int64, sortByCPU bool) []Row {
	type appAgg struct {
		container *agentpb.AppContainer
		cpu       float64
		mem       int64
	}
	aggs := make([]appAgg, 0, len(containers))
	for _, c := range containers {
		appName := c.GetAppName()
		var cpu float64
		var mem int64
		if len(c.GetServices()) > 1 {
			for _, svc := range c.GetServices() {
				key := appName + "_" + svc.GetName()
				cpu += cpuByID[key]
				mem += memByID[key]
			}
		} else {
			cpu = cpuByID[appName]
			mem = memByID[appName]
		}
		aggs = append(aggs, appAgg{container: c, cpu: cpu, mem: mem})
	}

	sort.SliceStable(aggs, func(i, j int) bool {
		if sortByCPU {
			return aggs[i].cpu > aggs[j].cpu
		}
		return aggs[i].mem > aggs[j].mem
	})

	var rows []Row
	for _, a := range aggs {
		c := a.container
		appName := c.GetAppName()
		appState := c.GetRunningState()
		if len(c.GetServices()) > 1 {
			rows = append(rows, Row{
				Name: appName,

				CPUPercent:    a.cpu,
				MemoryBytes:   a.mem,
				State:         appState,
				HasCPU:        appState == agentpb.AppRunningState_RUNNING,
				IsGroupHeader: true,
			})
			for _, svc := range c.GetServices() {
				key := appName + "_" + svc.GetName()
				svcState := svc.GetRunningState()
				rows = append(rows, Row{
					Service:     svc.GetName(),
					CPUPercent:  cpuByID[key],
					MemoryBytes: memByID[key],
					State:       svcState,
					HasCPU:      svcState == agentpb.AppRunningState_RUNNING,
					IsSubrow:    true,
				})
			}
		} else {
			rows = append(rows, Row{
				Name: appName,

				CPUPercent:  a.cpu,
				MemoryBytes: a.mem,
				State:       appState,
				HasCPU:      appState == agentpb.AppRunningState_RUNNING,
			})
		}
	}
	return rows
}

func Containers(ctx context.Context, client agentpb.WendyContainerServiceClient) ([]*agentpb.AppContainer, error) {
	stream, err := client.ListContainers(ctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	var out []*agentpb.AppContainer
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if c := resp.GetContainer(); c != nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// ErrResourceStatsUnimplemented identifies an agent without resource sampling.
var ErrResourceStatsUnimplemented error = unsupportedResourceStats{}

type unsupportedResourceStats struct{}

func (unsupportedResourceStats) Error() string {
	return "the device's agent does not support resource stats; update it with 'wendy device update'"
}

func (e unsupportedResourceStats) GRPCStatus() *status.Status {
	return status.New(codes.Unimplemented, e.Error())
}

func Resources(ctx context.Context, client agentpb.WendyContainerServiceClient) (*agentpb.GetResourceStatsResponse, error) {
	stats, err := client.GetResourceStats(ctx, &agentpb.GetResourceStatsRequest{})
	if status.Code(err) == codes.Unimplemented {
		return nil, ErrResourceStatsUnimplemented
	}
	return stats, err
}
func Storage(ctx context.Context, client agentpb.WendyAgentServiceClient) (*agentpb.DiskPartition, error) {
	if client == nil {
		return nil, fmt.Errorf("agent service unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := client.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return nil, err
	}
	if storage := resp.GetContainerStorage(); storage != nil {
		return storage, nil
	}
	// Older WendyOS agents report /data in the partition list but do not
	// identify container storage separately. Never substitute the root partition.
	for _, partition := range resp.GetPartitions() {
		if partition.GetMountpoint() == "/data" {
			return partition, nil
		}
	}
	return nil, fmt.Errorf("agent does not report container storage")
}
