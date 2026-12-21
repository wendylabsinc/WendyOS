package commands

import (
	"slices"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// --debug puts every container on the host network. A service that declares
// its own virtual network must not be sent both: the agent refuses a
// container with a virtual network and a second network policy.
func TestApplyDebugHostNetworkingCoversServiceNetworks(t *testing.T) {
	online := true
	virtual := appconfig.Entitlement{Type: appconfig.EntitlementNetwork, Mode: "virtual", Internet: &online, ServiceCIDR: "10.99.0.0/16"}
	for name, appLevel := range map[string][]appconfig.Entitlement{
		"service networks only":   nil,
		"app and service network": {virtual},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &appconfig.AppConfig{
				AppID:        "sh.wendy.debug",
				Entitlements: appLevel,
				Services: map[string]*appconfig.ServiceConfig{
					"api":    {Entitlements: []appconfig.Entitlement{virtual, {Type: appconfig.EntitlementGPU}}},
					"worker": {},
				},
			}
			applyDebugHostNetworking(cfg)
			if !cfg.Debug {
				t.Fatal("debug was not enabled")
			}
			for svcName, svc := range cfg.Services {
				sent := multiServiceCreateConfig(cfg, svcName, svc).Entitlements
				if err := appconfig.ValidateVirtualNetwork(sent); err != nil {
					t.Fatalf("service %s is sent %+v, which the agent refuses: %v", svcName, sent, err)
				}
				var modes []string
				for _, e := range sent {
					if e.Type == appconfig.EntitlementNetwork {
						modes = append(modes, e.Mode)
					}
				}
				if len(modes) != 1 || modes[0] != "host" {
					t.Fatalf("service %s network modes = %v, want one host entry", svcName, modes)
				}
			}
			sent := multiServiceCreateConfig(cfg, "api", cfg.Services["api"]).Entitlements
			if !slices.ContainsFunc(sent, func(e appconfig.Entitlement) bool { return e.Type == appconfig.EntitlementGPU }) {
				t.Fatalf("api is sent %+v, want its gpu entitlement kept", sent)
			}
		})
	}
}
