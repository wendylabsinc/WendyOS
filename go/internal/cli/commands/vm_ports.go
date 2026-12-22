package commands

import (
	"context"
	"fmt"
	"sort"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

func userVMForConnection(conn *grpcclient.AgentConnection) (string, error) {
	return managedvm.MatchingVM(conn, cliDial.VMStatuses)
}

var forwardVMPorts = func(ctx context.Context, name string, ports []int) error {
	s, err := vm.NewStore()
	if err != nil {
		return err
	}
	return s.EnsureTCPPorts(ctx, name, ports)
}

func prepareVMAppPorts(ctx context.Context, conn *grpcclient.AgentConnection, configs ...*appconfig.AppConfig) error {
	ports := vmAppPorts(configs...)
	if len(ports) == 0 {
		return nil
	}
	name, err := userVMForConnection(conn)
	if err != nil {
		return fmt.Errorf("finding simulator for app port forwarding: %w", err)
	}
	if name == "" {
		return nil
	}
	return forwardVMPorts(ctx, name, ports)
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
			if entitlement.Type == "http" && entitlement.Port != 0 {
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
