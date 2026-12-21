package containerd

import (
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// findBridgeEntitlement returns the network entitlement with mode "bridge"
// from entitlements, if one is present. ok == false means no bridge-mode
// wiring should happen for this container — callers must treat that as a
// complete no-op, mirroring findMeshEntitlement.
func findBridgeEntitlement(entitlements []appconfig.Entitlement) (ent appconfig.Entitlement, ok bool) {
	for _, e := range entitlements {
		if e.Type == appconfig.EntitlementNetwork && e.Mode == "bridge" {
			return e, true
		}
	}
	return appconfig.Entitlement{}, false
}

// isIsolatedService reports whether a container is a named service of an
// isolated app. Such a service gets an address on the per-app CNI bridge
// (needsCNIBridgeWiring) and the app's hosts file as /etc/hosts
// (mountServiceHosts), where its siblings look that address up by service
// name. Both ask this one function, so that no service gets an address without
// the hosts file (WDY-4452).
func isIsolatedService(isolation, serviceName string) bool {
	return isolation == "isolated" && serviceName != ""
}

// Start and teardown use the same bridge for isolated siblings, explicit
// virtual networks, legacy bridge, and legacy mesh with isolated networking.
func needsCNIBridgeWiring(isolation, serviceName string, entitlements []appconfig.Entitlement) bool {
	if isIsolatedService(isolation, serviceName) {
		return true
	}

	if needsPeerNetwork(isolation, entitlements) {
		return true
	}
	_, ok := findBridgeEntitlement(entitlements)
	return ok
}

// These attachments mount the per-app gateway in resolv.conf. The gateway
// answers Wendy names. Internet-enabled namespaces also get an upstream resolver.
func needsGatewayDNS(isolation string, entitlements []appconfig.Entitlement) bool {
	if needsPeerNetwork(isolation, entitlements) {
		return true
	}
	_, ok := findBridgeEntitlement(entitlements)
	return ok
}

// hasImplicitHostNetworkMode reports whether entitlements contains a network
// entitlement with an omitted/empty mode — the implicit-host default flagged
// for deprecation by specs/2026-07-05-network-bridge-default-design.md.
// Explicit modes ("host", "host-admin", "bridge", "mesh", "none") and apps
// with no network entitlement at all return false: the deprecation warning is
// about the *omission*, not about host networking itself.
func hasImplicitHostNetworkMode(entitlements []appconfig.Entitlement) bool {
	for _, e := range entitlements {
		if e.Type == appconfig.EntitlementNetwork && e.Mode == "" {
			return true
		}
	}
	return false
}

func needsPeerNetwork(isolation string, entitlements []appconfig.Entitlement) bool {
	ent, ok := findMeshEntitlement(entitlements)
	return ok && (ent.Mode == "virtual" || isolation == "isolated")
}

// needsInternetDefaultRoute controls both the CNI default route and its owned forwarding grant.
func needsInternetDefaultRoute(entitlements []appconfig.Entitlement) bool {
	_, bridge := findBridgeEntitlement(entitlements)
	peer, ok := findMeshEntitlement(entitlements)
	if ok {
		return peer.AllowsInternet()
	}
	return bridge
}

const labelSharedVirtualNetwork = "sh.wendy/network.shared-virtual"

// A secondary joins its primary's live namespace. Its manifest still carries
// the full group entitlement, but only the primary owns CNI ADD/DEL and DNS.
func networkWiringEntitlements(labels map[string]string) []appconfig.Entitlement {
	entries := parseEntitlementsFromAnnotations(labels)
	if labels[labelSharedVirtualNetwork] == "true" {
		return slices.DeleteFunc(entries, func(e appconfig.Entitlement) bool { return e.Type == appconfig.EntitlementNetwork })
	}
	return entries
}
