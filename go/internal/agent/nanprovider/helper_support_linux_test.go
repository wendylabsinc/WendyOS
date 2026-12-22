package nanprovider

import (
	"errors"
	"os/exec"
	"testing"
)

func TestMeshHelperSupport(t *testing.T) {
	exit := exec.Command("sh", "-c", "exit 2").Run()
	const usage = "Usage: wendyos-nan <command> [arguments]\n  ndi-create [interface]\n"
	for _, tc := range []struct {
		name, output string
		err, want    error
	}{
		{"current", usage + "  mesh-ndi-create  Apply mesh firewall\n", exit, nil},
		{"legacy", usage, exit, errUpgradeNAN},
		{"truncated", "Usage: wendyos-nan ", exit, exit},
		{"transient", usage, exec.ErrNotFound, exec.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := checkMeshHelper(tc.output, tc.err); !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
