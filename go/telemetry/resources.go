package telemetry

import (
	"context"

	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Sampler tracks one device. Serialize calls and reset on session changes.
type Sampler struct {
	previous     *Sample
	storage      *pb.DiskPartition
	storageError string
	storageAt    time.Time
}
type ResourceRow struct {
	ID, App, Name     string
	State             pb.AppRunningState
	CPUPercent        float64
	HasCPU, IsService bool
	MemoryBytes       int64
}
type Snapshot struct {
	Host         *pb.HostStats
	CPUPercent   float64
	HasCPU       bool
	Storage      *pb.DiskPartition
	StorageError string
	Rows         []ResourceRow
}

func (s *Sampler) Sample(ctx context.Context, containersClient pb.WendyContainerServiceClient, agent pb.WendyAgentServiceClient) (*Snapshot, error) {
	containers, err := Containers(ctx, containersClient)
	if err != nil {
		return nil, err
	}
	stats, err := Resources(ctx, containersClient)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	current := NewSample(stats, now.UnixNano())
	result := snapshot(s.previous, current, containers)
	s.previous = &current
	if s.storageAt.IsZero() || now.Sub(s.storageAt) >= 10*time.Second {
		s.storageAt = now
		storageCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		storage, err := Storage(storageCtx, agent)
		cancel()
		if err != nil {
			s.storageError = err.Error()
		} else {
			s.storage, s.storageError = storage, ""
		}
	}
	result.Storage, result.StorageError = s.storage, s.storageError
	return result, nil
}
func snapshot(previous *Sample, current Sample, containers []*pb.AppContainer) *Snapshot {
	result := &Snapshot{Host: current.Host}
	cpus := uint32(1)
	if current.Host != nil && current.Host.GetCpuCount() > 0 {
		cpus = current.Host.GetCpuCount()
	}
	cpuByID := map[string]float64{}
	if previous != nil {
		result.HasCPU = previous.Host != nil && current.Host != nil && current.Host.GetCpuTotalJiffies() > previous.Host.GetCpuTotalJiffies()
		result.CPUPercent = HostCPUPercent(*previous, current)
		for id := range current.CPUTime {
			cpuByID[id] = ContainerCPUPercent(*previous, current, id, cpus)
		}
	}
	parent := ""
	for _, row := range Rows(containers, cpuByID, current.Memory, true) {
		name := row.Name
		if !row.IsSubrow {
			parent = row.Name
		} else {
			name = row.Service
		}
		id := parent
		if row.IsSubrow {
			id += "/" + name
		}
		result.Rows = append(result.Rows, ResourceRow{ID: id, App: parent, Name: name,
			State: row.State, CPUPercent: row.CPUPercent, HasCPU: previous != nil && row.HasCPU,
			MemoryBytes: row.MemoryBytes, IsService: row.IsSubrow})
	}
	return result
}
