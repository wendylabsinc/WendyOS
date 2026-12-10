package containerd

import (
	"os"
	"reflect"
	"testing"

	"github.com/containerd/containerd/v2/pkg/oci"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestSecureFastRPCCovers(t *testing.T) {
	bind := func(path string) specs.Mount {
		return specs.Mount{Destination: path, Source: path, Type: "bind"}
	}
	for _, tc := range []struct {
		name string
		spec *oci.Spec
		want []fastRPCCover
	}{
		{
			"each granted node stands in for the -secure name beside it",
			&oci.Spec{Mounts: []specs.Mount{bind("/dev"), bind("/dev/fastrpc-cdsp"), bind("/dev/fastrpc-gdsp0"), bind("/dev/dma_heap/system")}},
			[]fastRPCCover{
				{node: "/dev/fastrpc-cdsp", secure: "/dev/fastrpc-cdsp-secure"},
				{node: "/dev/fastrpc-gdsp0", secure: "/dev/fastrpc-gdsp0-secure"},
			},
		},
		{
			"the node is the host's path and the name is the container's",
			&oci.Spec{Mounts: []specs.Mount{{Destination: "/dev/fastrpc-cdsp", Source: "/host/dev/fastrpc-cdsp", Type: "bind"}}},
			[]fastRPCCover{{node: "/host/dev/fastrpc-cdsp", secure: "/dev/fastrpc-cdsp-secure"}},
		},
		{
			"a -secure name the spec mounts itself is left alone",
			&oci.Spec{Mounts: []specs.Mount{bind("/dev/fastrpc-cdsp"), bind("/dev/fastrpc-cdsp-secure")}},
			nil,
		},
		{
			"no FastRPC grant",
			&oci.Spec{Mounts: []specs.Mount{bind("/dev"), bind("/dev/accel/accel0")}},
			nil,
		},
		{"no spec", nil, nil},
	} {
		if got := secureFastRPCCovers(tc.spec); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A cover in the agent's own mount namespace would put the granted node over
// the host's -secure name, for every process on the device.
func TestTaskMountNamespaceRefusesTheAgentsOwn(t *testing.T) {
	ns, err := taskMountNamespace(uint32(os.Getpid()))
	if err == nil {
		ns.Close()
		t.Fatal("the agent's own mount namespace was handed out for covering")
	}
}
