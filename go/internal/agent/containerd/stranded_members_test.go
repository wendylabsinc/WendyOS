package containerd

import (
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestStrandedMembers(t *testing.T) {
	offline := appconfig.BuildEntitlementAnnotations([]appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "virtual"}})
	online := true
	internet := appconfig.BuildEntitlementAnnotations([]appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "virtual", Internet: &online}})
	// Namespace by task: the owner was redeployed into namespace 2, two
	// services still run in namespace 1, and the exited task has none.
	namespaces := map[uint32]int{100: 2, 200: 1, 250: 1, 300: 2}
	sameNamespace := func(a, b uint32) (bool, bool) {
		first, firstOK := namespaces[a]
		second, secondOK := namespaces[b]
		return first == second, firstOK && secondOK
	}
	members := []namespaceMember{
		{name: "app_worker", pid: 200, labels: offline},
		{name: "app_other_policy", pid: 250, labels: internet},
		{name: "app_joined", pid: 300, labels: offline},
		{name: "app_exited", pid: 400, labels: offline},
	}
	if got := strandedMembers(100, offline, members, sameNamespace); !slices.Equal(got, []string{"app_worker"}) {
		t.Fatalf("strandedMembers = %v, want only the worker a restart would bring into the owner's namespace", got)
	}
	if got := strandedMembers(500, offline, members, sameNamespace); len(got) != 0 {
		t.Fatalf("strandedMembers = %v for an owner that exited, want none", got)
	}
}
