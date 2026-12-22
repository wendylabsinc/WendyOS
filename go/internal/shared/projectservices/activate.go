package projectservices

import (
	"context"
	"fmt"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Activate creates and optionally starts selected services in dependency order.
// A secondary joins its primary's namespaces at creation time, so each running
// primary must acknowledge startup before its dependents are created. Hosts
// that already created the group may pass nil for create.
func Activate(ctx context.Context, service agentpb.WendyContainerServiceClient, ordered []string, configs map[string]*appconfig.AppConfig, create func(string) error, start bool, started func(string)) error {
	for _, name := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		if create != nil {
			if err := create(name); err != nil {
				return err
			}
		}
		if !start {
			continue
		}
		cfg := configs[name]
		streamCtx, cancel := context.WithCancel(WithAgentHook(ctx, cfg))
		_, err := deploy.Start(streamCtx, service, cfg.ContainerName())
		// Detached runs leave the container alive without owning its logs.
		cancel()
		if err != nil {
			return fmt.Errorf("starting service %s: %w", name, err)
		}
		if started != nil {
			started(name)
		}
	}
	return ctx.Err()
}
