// Package projectservices plans and deploys Compose and Wendy service groups
// to a caller-selected agent. Hosts provide image delivery and endpoint routing.
package projectservices

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// MaxConcurrentBuilds bounds parallel image builds by default.
const MaxConcurrentBuilds = 4

// ServiceImageRepo is the repository one service's image is built into and
// deployed from: <app>-<service>, lowercased because a repository name must be.
//
// It is one function because the name has to be identical in three places that
// never compare notes — the local build+push, the remote build's push target,
// and the reference createService starts the container from. A divergence there
// is silent: the build succeeds, the image lands under a name nothing reads,
// and the container comes up on whatever older image still holds the expected
// one.
func ServiceImageRepo(appID, service string) string {
	return fmt.Sprintf("%s-%s", strings.ToLower(appID), strings.ToLower(service))
}

// ServiceCreateConfig builds the per-service AppConfig transmitted to
// the agent for a standalone multi-service app. Each service carries the group
// identity and runtime context used for namespace sharing, ROS 2 environment
// injection, and container naming.
//
// Only the service's OWN readiness/hooks are copied. The group's top-level
// appCfg.Readiness/.Hooks are deliberately not copied here: those are the
// app-level fallback that fires once after every service has started (see
// AppLifecycleConfig), so copying them onto each
// per-service config would trigger hooks.postStart.agent for every container.
func ServiceCreateConfig(appCfg *appconfig.AppConfig, name string, svc *appconfig.ServiceConfig) *appconfig.AppConfig {
	cfg := &appconfig.AppConfig{
		AppID:       appCfg.AppID,
		ServiceName: name,
		Version:     appCfg.Version,
		Platform:    appCfg.Platform,
		Isolation:   appCfg.Isolation,
		Frameworks:  appCfg.Frameworks,
		Readiness:   svc.Readiness,
		Hooks:       svc.Hooks,
		// Tells the device whether the app still has a sketch.
		MCU: appCfg.MCU,
	}
	cfg.Entitlements = projectinput.DeduplicateEntitlements(appCfg.ContainerEntitlements(svc))
	if svc.Frameworks != nil {
		cfg.Frameworks = svc.Frameworks
	}
	// The per-service config carries no services map, so the agent's
	// ResolveResourcesForService has nothing to merge — resolve the app-level
	// default against this service's override here instead. Without this the
	// container is created with no limits at all (WDY-1729).
	cfg.Resources = appCfg.ResolveResourcesForService(name)
	return cfg
}

// ServiceLifecycleConfig builds the host-side lifecycle view for one
// services-map entry. It includes
// only HTTP entitlements declared by the service itself; inherited top-level
// HTTP belongs to the app-level lifecycle config and must run only once.
func ServiceLifecycleConfig(appID, name string, svc *appconfig.ServiceConfig) *appconfig.AppConfig {
	if svc == nil {
		return nil
	}
	return LifecycleConfig(appID, name, svc.Readiness, svc.Hooks, svc.Entitlements)
}

// SortedServiceErrorKeys returns the service names in failed, sorted, for stable
// error/report output.
func SortedServiceErrorKeys(failed map[string]error) []string {
	names := make([]string, 0, len(failed))
	for n := range failed {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// JoinServiceErrors builds a single error from a per-service failure map, in
// stable order.
func JoinServiceErrors(failed map[string]error) error {
	var errs []error
	for _, n := range SortedServiceErrorKeys(failed) {
		errs = append(errs, fmt.Errorf("service %s: %w", n, failed[n]))
	}
	return errors.Join(errs...)
}

// BuildConcurrency returns the default number of service images to
// build+push at once for a group of numServices.
func BuildConcurrency(numServices int) int {
	n := MaxConcurrentBuilds
	if n > numServices {
		n = numServices
	}
	if n < 1 {
		n = 1
	}
	return n
}

// ResolveBuildConcurrency returns the effective build+push concurrency for
// buildCount services. A positive override (--max-concurrency, WDY-1693) takes
// precedence over the default; either way the result is clamped to
// [1, buildCount].
func ResolveBuildConcurrency(buildCount, override int) int {
	if buildCount < 1 {
		return 1
	}
	n := BuildConcurrency(buildCount)
	if override > 0 {
		n = override
	}
	if n > buildCount {
		n = buildCount
	}
	if n < 1 {
		n = 1
	}
	return n
}

// LifecycleConfig returns a private synthetic AppConfig for host-side lifecycle
// execution. Only HTTP entitlements declared at this exact scope are copied;
// all other entitlements belong in the container create payload, not in the
// readiness/browser pipeline.
func LifecycleConfig(appID, serviceName string, readiness *appconfig.ReadinessConfig, hooks *appconfig.HooksConfig, entitlements []appconfig.Entitlement) *appconfig.AppConfig {
	httpEntitlements := make([]appconfig.Entitlement, 0, 1)
	for _, entitlement := range entitlements {
		if entitlement.Type == appconfig.EntitlementHTTP {
			httpEntitlements = append(httpEntitlements, entitlement)
		}
	}
	if readiness == nil && hooks == nil && len(httpEntitlements) == 0 {
		return nil
	}
	return &appconfig.AppConfig{
		AppID:        appID,
		ServiceName:  serviceName,
		Entitlements: httpEntitlements,
		Readiness:    readiness,
		Hooks:        hooks,
	}
}

// AppLifecycleConfig returns a private config carrying the top-level HTTP
// entitlement, readiness (including timeoutSeconds), and hooks. It fires once
// after ALL services have started. Its hooks.postStart.agent is never sent to
// the agent because there is no app-level container; validation/callers warn.
func AppLifecycleConfig(appID string, top *appconfig.AppConfig) *appconfig.AppConfig {
	if top == nil {
		return nil
	}
	return LifecycleConfig(appID, "", top.Readiness, top.Hooks, top.Entitlements)
}

// AgentHook returns a single service's device-side command, if present.
func AgentHook(appCfg *appconfig.AppConfig) string {
	if appCfg == nil || appCfg.Hooks == nil || appCfg.Hooks.PostStart == nil {
		return ""
	}
	return appCfg.Hooks.PostStart.Agent
}

// WithAgentHook attaches the device-side command to the start RPC only.
func WithAgentHook(ctx context.Context, appCfg *appconfig.AppConfig) context.Context {
	hook := AgentHook(appCfg)
	if hook == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, appconfig.PostStartAgentHookMetadataKey, hook)
}

// ValidateBeforeReplace asks the agent to check every service's create
// request before any service is replaced. A multi-service deploy creates its
// services one by one, so without the check a service the agent refuses
// leaves the services before it on the new version and the rest on the old
// one (WDY-3850). It reports every refusal at once. An agent that predates
// ValidateContainer answers Unimplemented, and the deploy goes on service by
// service as before. The first service is created first, so it names the
// container that shared-namespace services of this deployment will join.
func ValidateBeforeReplace(ctx context.Context, svc agentpb.WendyContainerServiceClient, names []string, request func(name string) (*agentpb.CreateContainerRequest, error)) error {
	var refusals []error
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := request(name)
		if err != nil {
			return err
		}
		if i == 0 {
			ctx = metadata.AppendToOutgoingContext(ctx, appconfig.NamespaceOwnerMetadataKey, req.GetAppName())
		}
		if _, err := svc.ValidateContainer(ctx, req); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if status.Code(err) == codes.Unimplemented {
				return nil
			}
			refusals = append(refusals, fmt.Errorf("service %s: %s", name, status.Convert(err).Message()))
		}
	}
	if len(refusals) > 0 {
		return fmt.Errorf("the device would refuse these services, so none of the %d services was replaced:\n%w", len(names), errors.Join(refusals...))
	}
	return nil
}
