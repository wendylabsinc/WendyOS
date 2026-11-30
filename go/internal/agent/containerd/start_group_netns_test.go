package containerd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/anypb"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// startGroupSecondary stores a service container of a multi-service app, lets
// join edit its spec the way container creation would, and runs StartContainer
// on it as far as the last step before a runtime is needed. It returns the
// spec's namespaces as created and as stored after the start; the latter are
// what NewTask would hand to the runtime.
func startGroupSecondary(t *testing.T, isolation string, join func(spec *localoci.Spec, containerID string)) (created, started []specs.LinuxNamespace) {
	t.Helper()
	oldDir := cniNetnsBindDir
	cniNetnsBindDir = t.TempDir()
	t.Cleanup(func() { cniNetnsBindDir = oldDir })

	name := ContainerName("sh.wendy.examples.ros2", "listener")
	spec := localoci.DefaultSpec("rootfs", []string{"/bin/sh"})
	join(spec, name)
	for _, ns := range spec.Linux.Namespaces {
		created = append(created, specs.LinuxNamespace{Type: specs.LinuxNamespaceType(ns.Type), Path: ns.Path})
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	typed, err := typeurl.MarshalAny(&specs.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	labels := wendyLabels("sh.wendy.examples.ros2", "listener", "1", nil, nil, isolation, []string{"talker"})
	// Stops the start at its secret mount: after the network namespace is
	// settled and the stale task is cleared, just before NewTask.
	labels[secretContentLabel] = "not-stored"
	store := &deviceSpecStore{record: containers.Container{
		ID: name, Labels: labels,
		Spec: &anypb.Any{TypeUrl: typed.GetTypeUrl(), Value: raw},
	}}
	remote, err := containerd.New("", containerd.WithServices(
		containerd.WithContainerStore(startPathStore{store}),
		containerd.WithTaskClient(runningTasks{})))
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	c := &Client{client: remote, namespace: "wendy-test", logger: zap.NewNop()}

	_, err = c.StartContainer(context.Background(), name, "", nil)
	if err == nil || !strings.Contains(err.Error(), "preparing app secrets") {
		t.Fatalf("the start was expected to stop at the app secrets, got: %v", err)
	}

	var saved specs.Spec
	if err := json.Unmarshal(store.record.Spec.GetValue(), &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Linux == nil {
		t.Fatal("the stored spec lost its Linux section")
	}
	return created, saved.Linux.Namespaces
}

// The talker/listener bug (WDY-4445): a secondary of a shared-namespace group
// is created joining its primary's namespaces, and the start cleared the
// network join as if it were a leftover CNI sandbox. The listener then ran in
// a network namespace of its own and never heard the talker.
func TestStartContainer_KeepsGroupNetworkNamespaceJoin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("group joins name procfs namespace paths (running %s)", runtime.GOOS)
	}
	for _, isolation := range []string{"shared-ipc", "shared-network"} {
		t.Run(isolation, func(t *testing.T) {
			// This process stands in for the primary's running task.
			primaryPID := uint32(os.Getpid())
			created, started := startGroupSecondary(t, isolation, func(spec *localoci.Spec, _ string) {
				anchors, err := localoci.JoinGroupNamespaces(spec, primaryPID, isolation)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range anchors {
					f.Close()
				}
			})

			for _, ns := range started {
				if ns.Type != specs.NetworkNamespace {
					continue
				}
				if want := fmt.Sprintf("/proc/%d/ns/net", primaryPID); ns.Path != want {
					t.Errorf("network namespace path = %q after the start; want the primary's %q", ns.Path, want)
				}
			}
			if !reflect.DeepEqual(started, created) {
				t.Errorf("the start changed the group's namespaces:\n got %+v\nwant %+v", started, created)
			}
		})
	}
}

// What the start still clears: a container that is not eligible for a reusable
// sandbox must not start in one its stored spec still names.
func TestStartContainer_ClearsStaleSandboxPathOfIneligibleContainer(t *testing.T) {
	created, started := startGroupSecondary(t, "shared-ipc", func(spec *localoci.Spec, containerID string) {
		if err := localoci.JoinNetworkNamespace(spec, networkSandboxPath(containerID)); err != nil {
			t.Fatal(err)
		}
	})

	if len(started) != len(created) {
		t.Fatalf("the start changed the namespace list:\n got %+v\nwant %+v", started, created)
	}
	for _, ns := range started {
		if ns.Type == specs.NetworkNamespace && ns.Path != "" {
			t.Errorf("network namespace path = %q after the start; want the stale sandbox path cleared", ns.Path)
		}
	}
}
