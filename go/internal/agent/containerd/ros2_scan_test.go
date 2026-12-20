package containerd

import (
	"context"
	"testing"

	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// The containerd client reads labels and spec separately, and fetches the
// task once to load it and again to read its status.
type scanContainerStore struct {
	ros2TestContainerStore
	failAt int
}

func (s *scanContainerStore) Get(ctx context.Context, id string) (containers.Container, error) {
	s.failAt--
	if s.failAt == 0 {
		return containers.Container{}, errdefs.ErrUnavailable
	}
	return s.ros2TestContainerStore.Get(ctx, id)
}

type scanTaskClient struct {
	ros2TestTaskClient
	failAt int
	code   codes.Code
	state  tasktypes.Status
}

func (s *scanTaskClient) Get(ctx context.Context, req *tasksapi.GetRequest, opts ...grpc.CallOption) (*tasksapi.GetResponse, error) {
	s.failAt--
	if s.failAt == 0 {
		return nil, status.Error(s.code, "task read failed")
	}
	resp, err := s.ros2TestTaskClient.Get(ctx, req, opts...)
	if err == nil {
		resp.Process.Status = s.state
	}
	return resp, err
}

func TestFindROS2ContainersDistinguishesFailedReadsFromStops(t *testing.T) {
	spec, err := typeurl.MarshalAny(&specs.Spec{Linux: &specs.Linux{}})
	if err != nil {
		t.Fatal(err)
	}
	record := containers.Container{ID: "camera", Spec: spec, Labels: map[string]string{appconfig.ROS2AnnotationKey: "distro=humble,domain_id=7"}}
	for _, tc := range []struct {
		name                   string
		metadataRead, taskRead int
		code                   codes.Code
		state                  tasktypes.Status
		unresolved, running    bool
	}{
		{"healthy", 0, 0, codes.OK, tasktypes.Status_RUNNING, false, true},
		{"labels unavailable", 1, 0, codes.OK, tasktypes.Status_RUNNING, true, false},
		{"spec unavailable", 2, 0, codes.OK, tasktypes.Status_RUNNING, true, true},
		{"task unavailable", 0, 1, codes.Unavailable, tasktypes.Status_RUNNING, true, false},
		{"status unavailable", 0, 2, codes.Unavailable, tasktypes.Status_RUNNING, true, false},
		{"status unknown", 0, 0, codes.OK, tasktypes.Status_UNKNOWN, true, false},
		{"no task", 0, 1, codes.NotFound, tasktypes.Status_RUNNING, false, false},
		{"gone before status", 0, 2, codes.NotFound, tasktypes.Status_RUNNING, false, false},
		{"stopped", 0, 0, codes.OK, tasktypes.Status_STOPPED, false, false},
		{"stopped despite failed spec", 2, 0, codes.OK, tasktypes.Status_STOPPED, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &scanContainerStore{ros2TestContainerStore{records: []containers.Container{record}}, tc.metadataRead}
			tasks := &scanTaskClient{ros2TestTaskClient{running: map[string]uint32{record.ID: 108}}, tc.taskRead, tc.code, tc.state}
			client, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(store), containerd.WithTaskClient(tasks)))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			c := &Client{client: client, namespace: "wendy", logger: zap.NewNop()}
			found, err := c.FindROS2Containers(t.Context())
			if err != nil || len(found) != 1 || found[0].ContainerID != record.ID || found[0].GraphUnresolved != tc.unresolved || found[0].Running != tc.running || (found[0].TaskPID != 0) != tc.running {
				t.Fatalf("targets %v, error %v, want unresolved=%v running=%v", found, err, tc.unresolved, tc.running)
			}
		})
	}
}
