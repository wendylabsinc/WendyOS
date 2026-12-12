package containerd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/containers"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/anypb"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// A reboot empties /run while containerd keeps an isolated service's container
// and its /etc/hosts mount. The start has to put the hosts file back before
// the task is created, or the runtime refuses the mount and the service never
// starts again.
func TestStartContainerRecreatesAMissingServiceHostsFile(t *testing.T) {
	oldNetns, oldHosts := cniNetnsBindDir, serviceHostsDir
	cniNetnsBindDir = t.TempDir()
	serviceHostsDir = filepath.Join(t.TempDir(), "hosts")
	t.Cleanup(func() { cniNetnsBindDir, serviceHostsDir = oldNetns, oldHosts })

	name := ContainerName("shop", "worker")
	hostsPath := filepath.Join(serviceHostsDir, "shop")
	spec := localoci.DefaultSpec("rootfs", []string{"/bin/sh"})
	localoci.InjectHostsMount(spec, hostsPath)
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	typed, err := typeurl.MarshalAny(&specs.Spec{})
	if err != nil {
		t.Fatal(err)
	}
	labels := wendyLabels("shop", "worker", "1", nil, nil, "isolated", []string{"api"})
	// Stops the start at its secret mount, just before a runtime is needed.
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

	// The start must return: recreating the file takes the client's lock.
	done := make(chan error, 1)
	go func() {
		_, err := c.StartContainer(context.Background(), name, "", nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "preparing app secrets") {
			t.Fatalf("the start was expected to stop at the app secrets, got: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the start did not return")
	}

	data, err := os.ReadFile(hostsPath)
	if err != nil {
		t.Fatalf("the hosts file was not put back before the task: %v", err)
	}
	if !strings.Contains(string(data), "localhost") {
		t.Fatalf("recreated hosts file has no localhost entry:\n%s", data)
	}
}
