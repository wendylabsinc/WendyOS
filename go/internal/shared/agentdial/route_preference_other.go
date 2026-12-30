//go:build !darwin && !linux && !windows

package agentdial

func networkInterfaceRoutePreference(string) RoutePreference { return RouteUnknown }
