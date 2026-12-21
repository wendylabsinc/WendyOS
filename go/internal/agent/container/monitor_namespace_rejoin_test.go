package container

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// strandedMonitorClient is a shared-network app whose worker runs outside the
// namespace of its redeployed owner, api.
type strandedMonitorClient struct {
	*fakeContainerd
	mu       sync.Mutex
	stranded []string
	stops    []string
	onStop   func()
}

func newStrandedMonitorClient() *strandedMonitorClient {
	return &strandedMonitorClient{
		fakeContainerd: &fakeContainerd{
			containers: []*agentpb.AppContainer{{
				AppName: "app", RunningState: agentpb.AppRunningState_RUNNING,
				Services: []*agentpb.ServiceEntry{
					{Name: "api", RunningState: agentpb.AppRunningState_RUNNING},
					{Name: "worker", RunningState: agentpb.AppRunningState_RUNNING},
				},
			}},
			started: make(chan string, 4),
		},
		stranded: []string{"app_worker"},
	}
}

func (f *strandedMonitorClient) StrandedNamespaceMembers(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stranded), nil
}

func (f *strandedMonitorClient) StopContainer(_ context.Context, name string) error {
	f.mu.Lock()
	f.stops = append(f.stops, name)
	f.mu.Unlock()
	if f.onStop != nil {
		f.onStop()
	}
	return nil
}

func (f *strandedMonitorClient) GroupRestartAppID(_ context.Context, name string) (string, bool) {
	if name == "app_api" || name == "app_worker" {
		return "app", true
	}
	return "", false
}

func (f *strandedMonitorClient) RestartGroup(context.Context, string) (map[string]<-chan services.ContainerOutput, error) {
	return nil, nil
}

func (f *strandedMonitorClient) stopCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.stops)
}

func waitForStart(t *testing.T, f *fakeContainerd) string {
	t.Helper()
	select {
	case name := <-f.started:
		return name
	case <-time.After(time.Second):
		t.Fatal("no container was started")
		return ""
	}
}

func TestMonitorRestartsServiceStrandedByAnOwnerRedeploy(t *testing.T) {
	f := newStrandedMonitorClient()
	m := newMonitorWithClient(f)
	// No restart policy: the worker still has to rejoin its owner.
	m.checkContainers(context.Background())
	if stops := f.stopCalls(); len(stops) != 0 {
		t.Fatalf("first check stopped %v; a whole-group deployment must get the chance to replace it", stops)
	}
	m.checkContainers(context.Background())
	if name := waitForStart(t, f.fakeContainerd); name != "app_worker" {
		t.Fatalf("started %q, want the stranded worker", name)
	}
	if stops := f.stopCalls(); !slices.Equal(stops, []string{"app_worker"}) {
		t.Fatalf("stopped %v, want only the stranded worker", stops)
	}
	if calls := f.startCallsSnapshot(); !slices.Equal(calls, []string{"app_worker"}) {
		t.Fatalf("started %v, want only the stranded worker", calls)
	}
}

func TestMonitorLeavesStrandedServiceToADeploymentOfItsGroup(t *testing.T) {
	for _, replaced := range []string{"app_worker", "app_api"} {
		t.Run(replaced, func(t *testing.T) {
			f := newStrandedMonitorClient()
			m := newMonitorWithClient(f)
			m.checkContainers(context.Background())
			resume := m.Suppress(replaced)
			m.checkContainers(context.Background())
			resume()
			// The replace restarted the count: one more check is not enough.
			m.checkContainers(context.Background())
			time.Sleep(20 * time.Millisecond)
			if stops, starts := f.stopCalls(), f.startCallsSnapshot(); len(stops) != 0 || len(starts) != 0 {
				t.Fatalf("stopped %v and started %v during a deployment of the group", stops, starts)
			}
			m.checkContainers(context.Background())
			if name := waitForStart(t, f.fakeContainerd); name != "app_worker" {
				t.Fatalf("started %q after the deployment left the worker stranded", name)
			}
		})
	}
}

func TestMonitorDoesNotRestartServiceThatRejoinedSinceTheCheck(t *testing.T) {
	f := newStrandedMonitorClient()
	m := newMonitorWithClient(f)
	f.mu.Lock()
	f.stranded = nil // A deployment replaced the worker after the check.
	f.mu.Unlock()
	m.rejoinNamespaceOwner(context.Background(), f, "app_worker")
	if stops, starts := f.stopCalls(), f.startCallsSnapshot(); len(stops) != 0 || len(starts) != 0 {
		t.Fatalf("stopped %v and started %v for a service in its owner's namespace", stops, starts)
	}
}

func TestMonitorDoesNotReviveStrandedServiceClaimedDuringItsStop(t *testing.T) {
	for name, claim := range map[string]func(*ContainerMonitor){
		"replace": func(m *ContainerMonitor) { m.Suppress("app_worker") },
		"user stop": func(m *ContainerMonitor) {
			m.Register("app_worker", RestartUnlessStopped, 0)
			m.MarkExplicitStop("app_worker")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStrandedMonitorClient()
			m := newMonitorWithClient(f)
			f.onStop = func() { claim(m) }
			m.rejoinNamespaceOwner(context.Background(), f, "app_worker")
			if stops := f.stopCalls(); len(stops) != 1 {
				t.Fatalf("stopped %v, want the stranded worker once", stops)
			}
			if starts := f.startCallsSnapshot(); len(starts) != 0 {
				t.Fatalf("started %v after a %s claimed the worker", starts, name)
			}
		})
	}
}

func TestMonitorDoesNotCountARejoinAsACrash(t *testing.T) {
	f := newStrandedMonitorClient()
	m := newMonitorWithClient(f)
	m.Register("app_worker", RestartUnlessStopped, 0)
	m.mu.Lock()
	m.rejoining["app_worker"] = true
	m.mu.Unlock()
	// The worker is down for the moment between its stop and its start.
	down := []*agentpb.AppContainer{{
		AppName: "app", RunningState: agentpb.AppRunningState_RUNNING,
		Services: []*agentpb.ServiceEntry{{Name: "api", RunningState: agentpb.AppRunningState_RUNNING}},
	}}
	if toRestart := m.planRestarts(down); len(toRestart) != 0 {
		t.Fatalf("planRestarts = %v during a rejoin, want none", toRestart)
	}
	m.mu.Lock()
	failures := m.states["app_worker"].FailureCount
	m.mu.Unlock()
	if failures != 0 {
		t.Fatalf("rejoin counted as %d crashes", failures)
	}
}
