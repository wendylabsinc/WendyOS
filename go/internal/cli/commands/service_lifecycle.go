package commands

import (
	"context"
	"errors"
	"os/exec"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// serviceHookRunner runs the per-service "wait for readiness → announce URL →
// fire postStart" sequence for multi-service runs (compose + services map).
// Readiness gates all explicit and synthesized host actions. A slow running
// service remains under observation until ready, stopped, canceled, or past
// readinessObserveFactor probe timeouts. Context cancellation suppresses every
// side effect, as does a watch session that has already completed the
// sequence for this container.
//
// Zero-value-ready except conn: construct with
// &serviceHookRunner{conn: conn, opts: opts}.
type serviceHookRunner struct {
	conn *grpcclient.AgentConnection
	// opts carries the watch session state, if any. Under `wendy run --watch`
	// each service completes this sequence after its first successful readiness
	// check only.
	opts runOptions
	wg   sync.WaitGroup
	mu   sync.Mutex
	cmds []*exec.Cmd // cli-hook children to reap in attached mode
	// tunnels holds the cloud app tunnels this run's services opened (see
	// resolveHookRoute); reap closes them. A watch session keeps its own set
	// in watchState so its tunnels outlive one deploy cycle.
	tunnels appTunnelSet
}

// runOne runs the readiness→announce→postStart sequence for a single service
// and blocks until it completes. ctx gates the readiness wait and the
// reachable-URL announcement; canceling it aborts both steps silently (no
// warning, no hook), matching Ctrl+C behavior on the single-container paths.
// hookCtx is the context the postStart CLI hook is spawned under: attached
// callers (via startAsync) pass the same runCtx as ctx, so canceling it after
// the run ends kills the hook too — mirroring run.go's
// `runCancel(); postStartCmd.Wait()`. Detached multi-service runs do not call
// runOne because they skip all host-side lifecycle work.
//
// A nil cfg, or a cfg that declares neither Readiness/Hooks nor an `http`
// entitlement, is a no-op: most services in a multi-service app don't opt
// into per-service lifecycle hooks, so runOne must not dial, warn, or print
// anything for them. Readiness and the postStart hook are both computed via
// effectiveReadiness/synthesizedOpenURLHook (the same helpers run.go's
// single-container path uses) rather than reading cfg.Readiness/cfg.Hooks
// directly: a service that declares only an `http` entitlement — no explicit
// readiness.tcpSocket — must still get an actual readiness wait and an
// auto-opened browser tab, not just the announceReachableURL text that
// already (via effectiveReadiness) assumes readiness was probed.
//
// The dial target for both readiness and the hook is resolveHookHost's
// result, not r.conn.Host directly — same reasoning as run.go's
// single-container path (see hostSideAppAddress): an active desktop VPN's
// mesh hostname wins; an IPv6-literal Host may be a rotating temporary
// address, so it prefers the agent-reported IP when one is available; and a
// cloud-tunnel connection's Host is the unresolvable asset name, so without
// the mesh it uses the agent-reported LAN address only when that answers from
// this machine; otherwise resolveHookRoute forwards the service's presented
// port through Wendy Cloud (a tunnel tied to hookCtx), and readiness and the
// hook are skipped with cloudHostSkipNotice only when it cannot.
// resolveHookRoute's announcement runs before the readiness wait (not after a
// successful one), mirroring run.go's documented tradeoff: the "App reachable
// at" line prints regardless of whether this service's probe later fails.
func (r *serviceHookRunner) runOne(ctx, hookCtx context.Context, cfg *appconfig.AppConfig) {
	if cfg == nil {
		return
	}
	readiness := effectiveReadiness(cfg)
	hooks := synthesizedOpenURLHook(cfg)
	if readiness == nil && hooks == nil {
		return
	}
	containerName := cfg.ContainerName()
	if !r.opts.beginHostLifecycle(containerName) {
		return
	}
	completed := false
	defer func() {
		if !completed {
			r.opts.abandonHostLifecycle(containerName)
		}
	}()

	// cfg.ServiceName is "" for the app-level fallback config (see
	// appLevelLifecycleConfig); containerDisplayName falls back to the bare
	// AppID in resolveHookRoute's notices rather than printing a dangling
	// "for :".
	tunnels := r.opts.watchState.appTunnels()
	if tunnels == nil {
		tunnels = &r.tunnels
	}
	route, hostOK := resolveHookRoute(ctx, hookCtx, r.conn, cfg, tunnels, r.opts.isWatch())
	if !hostOK {
		return
	}

	if !r.opts.hostReadinessConfirmed {
		if err := route.waitForReadiness(ctx, r.conn, cfg, r.opts.readinessTimeout); err != nil {
			// A relay Wendy Cloud refused is no readiness failure;
			// waitForReadiness has said what is skipped.
			if ctx.Err() == nil && !errors.Is(err, errCloudRelayRefused) {
				warnReadiness(ctx, r.conn, cfg.AppID, err)
			}
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	effectiveCfg := cfg
	if hooks != cfg.Hooks {
		clone := *cfg
		clone.Hooks = hooks
		effectiveCfg = &clone
	}
	if ctx.Err() != nil {
		return
	}

	browserURL, err := prepareOperatorBrowserURL(hookCtx, r.conn, effectiveCfg, route.host)
	if err != nil {
		if hookCtx.Err() == nil {
			cliNotice("Unable to open the mesh app locally: %v", err)
		}
		return
	}
	route.browserURL = browserURL
	r.opts.completeHostLifecycle(containerName)
	completed = true
	cmd := startRoutedPostStartHook(hookCtx, effectiveCfg, route, cfg.ServiceName)
	if cmd != nil {
		if r.opts.isWatch() {
			r.opts.watchState.reapCommand(cmd)
			return
		}
		r.mu.Lock()
		r.cmds = append(r.cmds, cmd)
		r.mu.Unlock()
	}
}

// startAsync runs runOne on a goroutine tracked by r.wg, using runCtx as both
// the readiness/announce context and the postStart hook's context. Attached
// multi-service paths use this so a slow or failing readiness probe on one
// service never delays starting the next; canceling runCtx once the overall
// run ends also terminates any still-running cli hook, so callers should
// follow up with reap() the same way run.go cancels runCtx before waiting on
// postStartCmd.
func (r *serviceHookRunner) startAsync(runCtx context.Context, cfg *appconfig.AppConfig) {
	hookCtx := runCtx
	if r.opts.isWatch() {
		hookCtx = r.opts.watchState.hookContext(runCtx)
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.runOne(runCtx, hookCtx, cfg)
	}()
}

// spawn runs fn on a goroutine tracked by r.wg, so a later reap() waits for it
// and any cli-hook children it registers via runOne. Unlike startAsync (which
// wraps a single runOne), spawn lets the caller gate runOne behind custom
// preconditions while keeping it part of the run's teardown — the compose
// app-level fallback uses it to wait for every service's Started ack, then
// re-check runCtx, before firing. Because reap() runs only after those Started
// acks have all been released and runCtx has been canceled, the spawned
// goroutine can never block reap indefinitely.
func (r *serviceHookRunner) spawn(fn func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn()
	}()
}

// reap waits for every startAsync'd runOne to finish, then waits on each
// tracked cli-hook child so its exit status is collected and no zombie is
// left behind, then closes the run's cloud app tunnels. Callers invoke it
// after canceling runCtx, mirroring run.go's
// `runCancel(); postStartCmd.Wait()`. Wait errors are ignored — the caller
// only needs the process reaped, not its exit status.
func (r *serviceHookRunner) reap() {
	r.wg.Wait()
	r.mu.Lock()
	cmds := r.cmds
	r.mu.Unlock()
	for _, cmd := range cmds {
		_ = cmd.Wait()
	}
	r.tunnels.closeAll()
}

// lifecycleConfig returns a private synthetic AppConfig for CLI-side lifecycle
// execution. Only HTTP entitlements declared at this exact scope are copied;
// all other entitlements belong in the container create payload, not in the
// readiness/browser pipeline.
func lifecycleConfig(appID, serviceName string, readiness *appconfig.ReadinessConfig, hooks *appconfig.HooksConfig, entitlements []appconfig.Entitlement) *appconfig.AppConfig {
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

// appLevelLifecycleConfig returns a private config carrying the top-level HTTP
// entitlement, readiness (including timeoutSeconds), and hooks. It fires once
// after ALL services have started. Its hooks.postStart.agent is never sent to
// the agent because there is no app-level container; validation/callers warn.
func appLevelLifecycleConfig(appID string, top *appconfig.AppConfig) *appconfig.AppConfig {
	if top == nil {
		return nil
	}
	return lifecycleConfig(appID, "", top.Readiness, top.Hooks, top.Entitlements)
}
