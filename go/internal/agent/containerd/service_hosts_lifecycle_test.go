package containerd

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	tasktypes "github.com/containerd/containerd/api/types/task"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"github.com/containernetworking/plugins/plugins/ipam/host-local/backend/disk"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// hostsAppStore is a container store holding every service of one app.
type hostsAppStore struct {
	containers.Store
	records map[string]containers.Container
	listErr error
}

func (s *hostsAppStore) Get(_ context.Context, id string) (containers.Container, error) {
	record, ok := s.records[id]
	if !ok {
		return containers.Container{}, errdefs.ErrNotFound
	}
	return record, nil
}

func (s *hostsAppStore) List(context.Context, ...string) ([]containers.Container, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	ids := make([]string, 0, len(s.records))
	for id := range s.records {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]containers.Container, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.records[id])
	}
	return out, nil
}

func (s *hostsAppStore) Update(_ context.Context, record containers.Container, _ ...string) (containers.Container, error) {
	s.records[record.ID] = record
	return record, nil
}

// hostsAppTasks reports a running task for the named containers and, as
// containerd does, NotFound for the others.
type hostsAppTasks struct {
	tasksapi.TasksClient
	running map[string]bool
	getErr  error
}

func (s *hostsAppTasks) Get(_ context.Context, req *tasksapi.GetRequest, _ ...grpc.CallOption) (*tasksapi.GetResponse, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	if !s.running[req.ContainerID] {
		return nil, status.Errorf(codes.NotFound, "no task for %s", req.ContainerID)
	}
	return &tasksapi.GetResponse{Process: &tasktypes.Process{ID: req.ContainerID, ContainerID: req.ContainerID, Pid: 1, Status: tasktypes.Status_RUNNING}}, nil
}

// hostsApp is the isolated app "shop" as an agent finds it: its service
// containers in containerd, each with the hosts mount, some with a running
// task, their addresses in the IPAM store, and the hosts file on disk.
type hostsApp struct {
	client    *Client
	store     *hostsAppStore
	tasks     *hostsAppTasks
	hostsPath string
	before    os.FileInfo
}

// newHostsApp sets the app up with the given services (name -> leased
// address), of which only those in running have a task, and a hosts file that
// lists all of them, as the agent that started them left it. The returned
// client is a new agent process: it remembers no addresses.
func newHostsApp(t *testing.T, leases map[string]string, running ...string) *hostsApp {
	t.Helper()
	withTempSubnetRegistry(t)
	oldNetns := cniNetnsBindDir
	cniNetnsBindDir = t.TempDir()
	t.Cleanup(func() { cniNetnsBindDir = oldNetns })
	dir := withTempServiceHostsDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	app := &hostsApp{store: &hostsAppStore{records: map[string]containers.Container{}}, hostsPath: filepath.Join(dir, "shop")}

	spec := localoci.DefaultSpec("rootfs", []string{"/bin/sh"})
	localoci.InjectHostsMount(spec, app.hostsPath)
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	typed, err := typeurl.MarshalAny(&specs.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	ipam, err := disk.New("wendy-shop", filepath.Join(filepath.Dir(cniSubnetRegistryPath), "shop"))
	if err != nil {
		t.Fatal(err)
	}
	defer ipam.Close()
	for service, ip := range leases {
		name := ContainerName("shop", service)
		app.store.records[name] = containers.Container{
			ID:     name,
			Labels: wendyLabels("shop", service, "1", nil, nil, "isolated", nil),
			Spec:   &anypb.Any{TypeUrl: typed.GetTypeUrl(), Value: raw},
		}
		if ok, err := ipam.Reserve(name, "eth0", net.ParseIP(ip), "0"); err != nil || !ok {
			t.Fatalf("leasing %s to %s: %v %v", ip, name, ok, err)
		}
	}
	if err := writeHostsFile(app.hostsPath, leases); err != nil {
		t.Fatalf("writeHostsFile: %v", err)
	}
	if app.before, err = os.Stat(app.hostsPath); err != nil {
		t.Fatal(err)
	}

	app.tasks = &hostsAppTasks{running: map[string]bool{}}
	for _, service := range running {
		app.tasks.running[ContainerName("shop", service)] = true
	}
	remote, err := containerd.New("", containerd.WithServices(
		containerd.WithContainerStore(app.store), containerd.WithTaskClient(app.tasks)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	app.client = &Client{client: remote, namespace: "wendy-test", logger: zap.NewNop()}
	return app
}

// requireHostsFile fails unless the hosts file lists exactly want (after the
// localhost line) and is still the file the running containers have mounted.
func (a *hostsApp) requireHostsFile(t *testing.T, want ...string) {
	t.Helper()
	data, err := os.ReadFile(a.hostsPath)
	if err != nil {
		t.Fatalf("reading the hosts file: %v", err)
	}
	if got, want := string(data), hostsLocalhostLine+strings.Join(want, ""); got != want {
		t.Errorf("hosts file = %q, want %q", got, want)
	}
	now, err := os.Stat(a.hostsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(a.before, now) {
		t.Error("the hosts file was replaced; the running services keep reading the old one")
	}
}

// After an agent restart the new process has no addresses in memory. Starting
// one service must not cost its running siblings their lines, and a service
// that stopped while the agent was away must lose its line.
func TestStartAfterAgentRestartKeepsRunningSiblings(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api":    "10.143.211.146", // still running
		"db":     "10.143.211.147", // exited while the agent was down
		"worker": "10.143.211.148", // the service being started again
	}, "api")
	worker := app.store.records["shop_worker"]
	// Stops the start at its secret mount, just before a runtime is needed.
	worker.Labels[secretContentLabel] = "not-stored"

	_, err := app.client.StartContainer(context.Background(), "shop_worker", "", nil)
	if err == nil || !strings.Contains(err.Error(), "preparing app secrets") {
		t.Fatalf("the start was expected to stop at the app secrets, got: %v", err)
	}
	// worker has no line yet: its old address is released before the new one
	// is assigned.
	app.requireHostsFile(t, "10.143.211.146\tapi\n")
}

// Stopping one service removes its line and keeps the lines of the siblings
// that still run, also when the agent restarted in between.
func TestStopAfterAgentRestartRemovesOnlyTheStoppedService(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api":    "10.143.211.146",
		"db":     "10.143.211.147",
		"worker": "10.143.211.148",
	}, "api", "db")

	if err := app.client.StopContainer(context.Background(), "shop_worker"); err != nil {
		t.Fatalf("StopContainer: %v", err)
	}
	app.requireHostsFile(t, "10.143.211.146\tapi\n", "10.143.211.147\tdb\n")
}

// A whole-app stop leaves no service in the file.
func TestWholeAppStopEmptiesTheHostsFile(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api":    "10.143.211.146",
		"worker": "10.143.211.148",
	})

	if err := app.client.StopContainer(context.Background(), "shop"); err != nil {
		t.Fatalf("StopContainer: %v", err)
	}
	app.requireHostsFile(t)
}

// A restart gives a service a new address. Its line goes once its old task is
// gone, before the old address is released, and comes back with the new
// address. The running sibling reads both changes in the file it already has.
func TestRestartMovesTheServiceLineToItsNewAddress(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api":    "10.143.211.146",
		"worker": "10.143.211.147",
	}, "api")
	c, ctx := app.client, context.Background()
	// This agent started both services itself; worker has since crashed.
	c.serviceIPs = map[string]map[string]string{"shop": {"api": "10.143.211.146", "worker": "10.143.211.147"}}
	c.serviceIPsLoaded = map[string]bool{"shop": true}
	// Stops the start at its secret mount, just before a runtime is needed.
	app.store.records["shop_worker"].Labels[secretContentLabel] = "not-stored"

	_, err := c.StartContainer(ctx, "shop_worker", "", nil)
	if err == nil || !strings.Contains(err.Error(), "preparing app secrets") {
		t.Fatalf("the start was expected to stop at the app secrets, got: %v", err)
	}
	app.requireHostsFile(t, "10.143.211.146\tapi\n")

	// The fakes cannot take the start past its task. What it does once CNI
	// ADD has assigned the new address:
	c.mu.Lock()
	c.recordServiceIP("shop", "worker", "10.143.211.150")
	err = c.publishServiceHostsLocked(ctx, "shop", app.hostsPath, false)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("publishServiceHostsLocked: %v", err)
	}
	app.requireHostsFile(t, "10.143.211.146\tapi\n", "10.143.211.150\tworker\n")
}

// A delete takes the service out of the hosts file before anything else
// happens to it, and leaves its running sibling in.
func TestDeleteRemovesTheServiceLine(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api":    "10.143.211.146",
		"worker": "10.143.211.147",
	}, "api", "worker")
	labels := app.store.records["shop_worker"].Labels

	// The fake container cannot say whether it has a task, which ends the
	// delete right after the hosts file was updated.
	_, err := app.client.deleteOne(context.Background(),
		retirementUnknownTaskForTest{retirementContainerForTest{id: "shop_worker", labels: labels}}, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("deleteOne error = %v, want the task lookup's", err)
	}
	app.requireHostsFile(t, "10.143.211.146\tapi\n")
}

// A redeploy creates a service while its siblings run. After an agent restart
// the create must still seed the file with them, into the file they have
// mounted, and must do so from the addresses in force: here the file on disk
// has lost api and still lists db, which has exited.
func TestCreateAfterAgentRestartSeedsFromRunningSiblings(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api": "10.143.211.146",
		"db":  "10.143.211.147",
	}, "api")
	if err := writeHostsFile(app.hostsPath, map[string]string{"db": "10.143.211.147"}); err != nil {
		t.Fatal(err)
	}
	c := app.client
	spec := localoci.DefaultSpec("rootfs", []string{"/bin/sh"})
	cfg := &appconfig.AppConfig{AppID: "shop", ServiceName: "worker", Isolation: "isolated"}

	c.mu.Lock()
	err := c.mountServiceHosts(context.Background(), spec, cfg, "shop", "worker")
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("mountServiceHosts: %v", err)
	}
	app.requireHostsFile(t, "10.143.211.146\tapi\n")
}

// When the agent starts, a service that exited while it was down leaves the
// hosts file without any start or stop having to come along.
func TestAgentStartDropsServicesThatExitedMeanwhile(t *testing.T) {
	app := newHostsApp(t, map[string]string{
		"api": "10.143.211.146",
		"db":  "10.143.211.147",
	}, "api")
	c := app.client

	c.mu.Lock()
	c.syncServiceHostsLocked(context.Background(), "shop")
	c.mu.Unlock()
	app.requireHostsFile(t, "10.143.211.146\tapi\n")

	// An app whose containers have no hosts file does not get one.
	if err := os.Remove(app.hostsPath); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.syncServiceHostsLocked(context.Background(), "shop")
	c.mu.Unlock()
	if _, err := os.Stat(app.hostsPath); !os.IsNotExist(err) {
		t.Fatalf("a hosts file was created for an app that had none; stat err = %v", err)
	}
}

// If containerd cannot say which services run, the file keeps the lines it
// has: taking a running sibling out would be worse than a stale line.
func TestHostsFileIsLeftAloneWhenRunningServicesAreUnknown(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fail, recover func(*hostsApp)
	}{
		{
			name:    "containers cannot be listed",
			fail:    func(a *hostsApp) { a.store.listErr = errors.New("containerd is restarting") },
			recover: func(a *hostsApp) { a.store.listErr = nil },
		},
		{
			name:    "a task's state cannot be read",
			fail:    func(a *hostsApp) { a.tasks.getErr = status.Error(codes.Unavailable, "containerd is restarting") },
			recover: func(a *hostsApp) { a.tasks.getErr = nil },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newHostsApp(t, map[string]string{
				"api":    "10.143.211.146",
				"worker": "10.143.211.147",
			}, "api", "worker")
			c, ctx := app.client, context.Background()
			tc.fail(app)

			// worker restarts and is given a new address meanwhile.
			c.mu.Lock()
			c.dropServiceAddressLocked(ctx, "shop_worker", app.store.records["shop_worker"].Labels)
			c.recordServiceIP("shop", "worker", "10.143.211.150")
			err := c.publishServiceHostsLocked(ctx, "shop", app.hostsPath, false)
			c.mu.Unlock()
			if err != nil {
				t.Fatalf("publishServiceHostsLocked: %v", err)
			}
			app.requireHostsFile(t, "10.143.211.146\tapi\n", "10.143.211.147\tworker\n")

			// Once containerd answers again the file catches up.
			tc.recover(app)
			c.mu.Lock()
			c.syncServiceHostsLocked(ctx, "shop")
			c.mu.Unlock()
			app.requireHostsFile(t, "10.143.211.146\tapi\n", "10.143.211.150\tworker\n")
		})
	}
}

// Looking up addresses must not leave IPAM state behind for an app that has
// none, and containers that are not services of an isolated app are not the
// hosts file's business.
func TestServiceAddressLookupLeavesOtherAppsAlone(t *testing.T) {
	app := newHostsApp(t, map[string]string{"api": "10.143.211.146"}, "api")
	c, ctx := app.client, context.Background()
	ipamDir := filepath.Join(filepath.Dir(cniSubnetRegistryPath), "shop")
	if err := os.RemoveAll(ipamDir); err != nil {
		t.Fatal(err)
	}

	c.mu.Lock()
	loaded := c.loadServiceAddressesLocked(ctx, "shop")
	c.mu.Unlock()
	if !loaded || len(c.serviceIPs["shop"]) != 0 {
		t.Fatalf("loaded = %v, addresses = %v; want loaded with none", loaded, c.serviceIPs["shop"])
	}
	if _, err := os.Stat(ipamDir); !os.IsNotExist(err) {
		t.Fatalf("the lookup created IPAM state for an app without any; stat err = %v", err)
	}

	// A single-container app, and a service of an app that is not isolated.
	plain := &Client{logger: zap.NewNop()}
	plain.mu.Lock()
	plain.dropServiceAddressLocked(ctx, "cam", wendyLabels("cam", "", "1", nil, nil, "isolated", nil))
	plain.dropServiceAddressLocked(ctx, "stack_web", wendyLabels("stack", "web", "1", nil, nil, "shared-network", nil))
	plain.mu.Unlock()
}
