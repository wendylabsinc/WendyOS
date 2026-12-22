// Package projectcheck validates Wendy project requirements against an agent.
package projectcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// AgentVersion reuses the liveness/version probe already performed while
// establishing a direct-agent connection. Cloud and test connections that do
// not probe during dial still perform the RPC here, then make the result
// available to later run phases on this connection.
func AgentVersion(ctx context.Context, conn *grpcclient.AgentConnection) (*agentpb.GetAgentVersionResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if resp, ok := conn.CachedAgentVersion(); ok {
		return resp, nil
	}
	resp, err := conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		return nil, err
	}
	conn.CacheAgentVersion(resp)
	return resp, nil
}

// DeviceFingerprintKey derives a stable per-device key from the agent version
// response. The agent's public key is the most stable identifier when present;
// otherwise we fall back to a generic key (the worst case is that two devices
// without public keys share a fingerprint slot and occasionally rebuild).
func DeviceFingerprintKey(v *agentpb.GetAgentVersionResponse) string {
	if pk := v.GetPublicKey(); pk != "" {
		sum := sha256.Sum256([]byte(pk))
		return hex.EncodeToString(sum[:8])
	}
	return "default"
}

// ServiceSubset returns a selected service and all of its transitive
// dependencies. An empty selector returns all services.
func ServiceSubset(services map[string]*appconfig.ServiceConfig, only string) (map[string]*appconfig.ServiceConfig, error) {
	if only == "" {
		return services, nil
	}

	svc, ok := services[only]
	if !ok {
		return nil, fmt.Errorf("service %q not found in services map", only)
	}

	subset := map[string]*appconfig.ServiceConfig{only: svc}
	var walk func(name string) error
	walk = func(name string) error {
		svc, ok := services[name]
		if !ok || svc == nil {
			return nil
		}
		for _, dep := range svc.DependsOn {
			if _, seen := subset[dep]; !seen {
				depSvc, ok := services[dep]
				if !ok {
					return fmt.Errorf("service %q depends on unknown service %q", name, dep)
				}
				subset[dep] = depSvc
				if err := walk(dep); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(only); err != nil {
		return nil, err
	}
	return subset, nil
}
