package projectports

import (
	"context"
	"fmt"
	"sort"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// PrepareVMAppPorts verifies ownership before forwarding the app ports into a running VM.
func (p Policy) PrepareVMAppPorts(ctx context.Context, conn *grpcclient.AgentConnection, configs ...*appconfig.AppConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ports := vmAppPorts(configs...)
	if len(ports) == 0 {
		return nil
	}
	name, err := p.vmName(conn)
	if err != nil {
		return fmt.Errorf("finding simulator for app port forwarding: %w", err)
	}
	if name == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.Forward != nil {
		return p.Forward(ctx, name, ports)
	}
	store, err := p.store()
	if err != nil {
		return err
	}
	return store.EnsureTCPPorts(ctx, name, ports)
}

func vmAppPorts(configs ...*appconfig.AppConfig) []int {
	seen := map[int]bool{}
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		for _, entitlement := range cfg.Entitlements {
			if entitlement.Type == appconfig.EntitlementNetwork {
				for _, mapping := range entitlement.Ports {
					// The container runtime publishes Container on the guest's
					// Host port. QEMU must forward that published port, not the
					// private port inside the container.
					if mapping.Host != 0 {
						seen[int(mapping.Host)] = true
					}
				}
			}
			if entitlement.Type == appconfig.EntitlementHTTP && entitlement.Port != 0 {
				seen[entitlement.Port] = true
			}
		}
		if cfg.Readiness != nil && cfg.Readiness.TCPSocket != nil && cfg.Readiness.TCPSocket.Port != 0 {
			seen[cfg.Readiness.TCPSocket.Port] = true
		}
	}
	ports := make([]int, 0, len(seen))
	for port := range seen {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	return ports
}

func (p Policy) vmName(conn *grpcclient.AgentConnection) (string, error) {
	if conn == nil {
		return "", nil
	}
	statuses := p.VMStatuses
	if statuses == nil {
		statuses = func() ([]vm.Status, error) {
			store, err := p.store()
			if err != nil {
				return nil, err
			}
			return store.Statuses()
		}
	}
	return vm.MatchAgentEndpoint(conn.SimulatorName, conn.Addr, conn.Reconnect != nil, statuses)
}
