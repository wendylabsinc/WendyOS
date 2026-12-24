package containerd

import (
	"context"
	"io"
	"syscall"
	"testing"
	"time"

	cgroupv2 "github.com/containerd/cgroups/v3/cgroup2/stats"
	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types"
	tasktypes "github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/typeurl/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
)

type exitingTask struct{ outputTaskForTest }

func (exitingTask) Metrics(context.Context) (*types.Metric, error) { return nil, nil }

func TestTaskCrashTelemetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		code uint32
		want bool
	}{
		{"nonzero", 137, true},
		{"clean", 0, false},
		{"wait canceled", 255, false},
		{"explicit stop", 143, false},
		{"failed stop", 1, true},
		{"replacement", 137, false},
		{"NPU stop", 143, false},
		{"exit before stop", 1, true},
		{"same PID new task", 1, false},
		{"host shutdown", 137, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &shutdownExitStore{record: containers.Container{ID: "app"}}
			remote, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(store)))
			if err != nil {
				t.Fatal(err)
			}
			defer remote.Close()
			c := &Client{client: remote, namespace: "wendy", logger: zap.NewNop()}
			owner := c.trackTaskOutput("app", 1234)
			owner.version = "1.2.3"
			var reports []services.ContainerCrash
			c.SetCrashReporter(func(crash services.ContainerCrash) { reports = append(reports, crash) })
			var waitErr error
			stop := newFakeTeardownTask()
			stop.exitOnSignal = syscall.SIGTERM
			switch tc.name {
			case "wait canceled":
				waitErr = context.Canceled
			case "explicit stop", "exit before stop":
				err = c.terminateTask(t.Context(), stop, "app", syscall.SIGTERM, time.Second, time.Second)
			case "failed stop":
				stop.exitOnSignal = 0
				stop.waitCh <- *containerd.NewExitStatus(255, time.Time{}, context.Canceled)
				stop.deleteErr = context.Canceled
				if err := c.terminateTask(t.Context(), stop, "app", syscall.SIGTERM, time.Second, time.Second); err == nil {
					t.Fatal("expected teardown failure")
				}
			case "replacement":
				stop.exitOnSignal = syscall.SIGKILL
				err = c.terminateReplacedTask(t.Context(), stop, "app", false, false)
			case "NPU stop":
				err = c.terminateNPUTask(t.Context(), stop, "app")
			case "same PID new task":
				c.trackTaskOutput("app", 1234)
			case "host shutdown":
				c.hostShutdown.Store(true)
			}
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now()
			if tc.name == "exit before stop" {
				at = at.Add(-time.Hour)
			}
			exit := make(chan containerd.ExitStatus, 1)
			exit <- *containerd.NewExitStatus(tc.code, at, waitErr)
			output := make(chan services.ContainerOutput, 1)
			outR, outW := io.Pipe()
			errR, errW := io.Pipe()
			c.streamOutput(t.Context(), exitingTask{}, exit, output, "app", "", 0, owner, outR, errR, outW, errW)
			if !(<-output).Done {
				t.Fatal("missing terminal marker")
			}
			if !tc.want {
				if len(reports) != 0 {
					t.Fatalf("unexpected crash: %v", reports)
				}
				return
			}
			want := services.ContainerCrash{Name: "app", Version: owner.version, ExitedAt: at, Code: tc.code, Reason: exitReasonCrashed}
			if len(reports) != 1 || reports[0] != want {
				t.Fatalf("got %v, want %v", reports, want)
			}
		})
	}
}

type recoveredCrashTasks struct {
	interruptedRecoveryTasks
	at time.Time
}

func (s *recoveredCrashTasks) Wait(ctx context.Context, _ *tasksapi.WaitRequest, _ ...grpc.CallOption) (*tasksapi.WaitResponse, error) {
	select {
	case <-s.exited:
		return &tasksapi.WaitResponse{ExitStatus: 137, ExitedAt: timestamppb.New(s.at)}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *recoveredCrashTasks) Metrics(context.Context, *tasksapi.MetricsRequest, ...grpc.CallOption) (*tasksapi.MetricsResponse, error) {
	data, err := typeurl.MarshalAnyToProto(&cgroupv2.Metrics{MemoryEvents: &cgroupv2.MemoryEvents{OomKill: 1}})
	return &tasksapi.MetricsResponse{Metrics: []*types.Metric{{Data: data}}}, err
}

func TestRecoveredTaskCrashTelemetry(t *testing.T) {
	labels := wendyLabels("app", "worker", "2.0", nil, nil, "host", nil)
	store := &shutdownExitStore{record: containers.Container{ID: "app_worker", Labels: labels}}
	tasks := &recoveredCrashTasks{interruptedRecoveryTasks: interruptedRecoveryTasks{status: tasktypes.Status_RUNNING, exited: make(chan struct{})}, at: time.Now().UTC()}
	remote, err := containerd.New("", containerd.WithServices(containerd.WithContainerStore(store), containerd.WithTaskClient(tasks)))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	c := &Client{client: remote, namespace: "wendy", logger: zap.NewNop()}
	defer c.closeRecoveredTaskOutput()
	ctr, err := remote.LoadContainer(c.withNamespace(t.Context()), "app_worker")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan services.ContainerCrash, 1)
	c.SetCrashReporter(func(crash services.ContainerCrash) { got <- crash })
	if err := c.recoverTaskOutput(c.withNamespace(t.Context()), ctr, func(string, services.ContainerOutput) {}); err != nil {
		t.Fatal(err)
	}
	close(tasks.exited)
	select {
	case crash := <-got:
		want := services.ContainerCrash{Name: "app_worker", Version: "2.0", Code: 137, Reason: exitReasonOOMKilled, ExitedAt: tasks.at}
		if crash != want {
			t.Fatalf("got %v, want %v", crash, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no crash reported by recovered task")
	}
}
