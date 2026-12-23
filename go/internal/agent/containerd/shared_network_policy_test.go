package containerd

import (
	"context"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// A shared-namespace service must match its namespace owner's network policy.
// While a deployment is validated, the owner that the deployment replaces
// first does not count: the service will join its replacement instead.
func TestSharedNetworkConflict(t *testing.T) {
	offline := []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "virtual"}}
	online := true
	internet := []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork, Mode: "virtual", Internet: &online}}
	ownerLabels := appconfig.BuildEntitlementAnnotations(offline)
	replacing := services.WithReplacedNamespaceOwner(context.Background(), "app_api")

	if sharedNetworkConflict(context.Background(), true, "app_api", ownerLabels, offline) {
		t.Fatal("same policy reported as a conflict")
	}
	if !sharedNetworkConflict(context.Background(), true, "app_api", ownerLabels, internet) {
		t.Fatal("changed policy against an owner that stays was not a conflict")
	}
	if sharedNetworkConflict(replacing, true, "app_api", ownerLabels, internet) {
		t.Fatal("owner replaced by the same deployment still blocked validation")
	}
	if !sharedNetworkConflict(replacing, true, "app_db", ownerLabels, internet) {
		t.Fatal("a different running owner was ignored")
	}
	if !sharedNetworkConflict(replacing, false, "app_api", ownerLabels, internet) {
		t.Fatal("the real create ignored the running owner")
	}
}
