package containerd

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// containerd refuses an oversized label only when it creates the container,
// after the running version is gone. The agent checks labels first.
func TestCheckContainerLabelsRefusesOversizedLabel(t *testing.T) {
	if err := checkContainerLabels(map[string]string{"sh.wendy/entitlement.network": strings.Repeat("x", 4000)}); err != nil {
		t.Fatalf("label within the limit refused: %v", err)
	}
	err := checkContainerLabels(map[string]string{"sh.wendy/entitlement.network": strings.Repeat("x", 4546)})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("err = %v, want InvalidArgument naming the 4096-byte limit", err)
	}
}
