package containerd

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// sharedNetworkConflict reports whether a shared-namespace service would join
// an owner with another virtual network policy. While a deployment is
// validated, the owner it replaces first does not count: the service joins
// that replacement, which comes from the same manifest.
func sharedNetworkConflict(ctx context.Context, validateOnly bool, ownerID string, ownerLabels map[string]string, incoming []appconfig.Entitlement) bool {
	if validateOnly && ownerID == services.ReplacedNamespaceOwner(ctx) {
		return false
	}
	return !appconfig.CompatibleVirtualNetworks(parseEntitlementsFromAnnotations(ownerLabels), incoming)
}
