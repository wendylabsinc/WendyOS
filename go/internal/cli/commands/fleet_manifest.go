package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshname"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// fleetPeer is one discovered endpoint handed to a consuming component, matching
// the snapshot shape injected under a discovers "as" env var:
//
//	[{"name":"camera-01","url":"http://10.0.0.4:8000","group":"camera-*","status":"ready"}, ...]
type fleetPeer struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Group  string `json:"group"`
	Status string `json:"status"`
}

// meshPeer is a discovered peer device for a component. When AssetID is known it
// is addressed over the mesh as device-<AssetID>.mesh.wendy.internal (reachable
// LAN-direct or cloud-relay); Host is a direct-LAN fallback for older agents
// that don't advertise an asset id over mDNS.
type meshPeer struct {
	Name    string
	AssetID int32
	Host    string
}

// runFleetManifest deploys a wendy-fleet.json. Each component references an app
// directory (its own wendy.json holds the build/runtime config) and lists tags.
//
// By default components are placed by CLOUD asset tags (assigned with
// 'wendy fleet group add') and deployed over the cloud tunnel; with --lan they
// are placed by matching device names over mDNS. Cross-component discovery
// (discovers -> WENDY_FLEET_PEERS) resolves peers to their mesh names
// (device-<assetID>.mesh.wendy.internal), reachable LAN-direct or via cloud-relay by
// Joannis's mesh — so discovery now works in both cloud and LAN mode. The
// consuming component must run with a "mesh" network entitlement to reach them.
func runFleetManifest(ctx context.Context, opts runOptions, projectCwd string, manifest *appconfig.FleetManifest, lan bool, central, cloudGRPC, brokerURL string, timeout time.Duration) error {
	// Resolve, per component, the deploy targets and the discovered peers (name +
	// asset id, for mesh addressing).
	targetsByComp := make(map[string][]fleetTarget, len(manifest.Components))
	peersByComp := make(map[string][]meshPeer, len(manifest.Components))

	if lan {
		for name, comp := range manifest.Components {
			devs, err := lanDevicesForTags(ctx, comp.Tags, timeout)
			if err != nil {
				return err
			}
			for _, dev := range devs {
				targetsByComp[name] = append(targetsByComp[name], targetForDevice(dev))
				peersByComp[name] = append(peersByComp[name], meshPeer{Name: deviceShortName(dev), AssetID: dev.AssetID, Host: peerHost(dev)})
			}
		}
	} else {
		auth, err := pickAuthEntry(cloudGRPC)
		if err != nil {
			return err
		}
		assets, err := fetchCloudAssetsFiltered(ctx, auth, false)
		if err != nil {
			return err
		}
		seedPinsFromAssetsBestEffort(auth, assets)
		for name, comp := range manifest.Components {
			targetsByComp[name] = cloudTargetsForTags(auth, assets, comp.Tags, brokerURL)
			for _, a := range assetsWithAnyTag(assets, comp.Tags) {
				peersByComp[name] = append(peersByComp[name], meshPeer{Name: a.GetName(), AssetID: a.GetId()})
			}
		}
	}

	return deployFleetManifest(ctx, opts, projectCwd, manifest, lan, central, timeout, targetsByComp, peersByComp, deployToTarget)
}

func deployFleetManifest(ctx context.Context, opts runOptions, projectCwd string, manifest *appconfig.FleetManifest, lan bool, central string, timeout time.Duration, targetsByComp map[string][]fleetTarget, peersByComp map[string][]meshPeer, deploy fleetDeployFunc) (err error) {
	ctx = fleetOutputContext(ctx)
	progress := runProgressWriter(ctx)
	results := make([]fleetRunResult, 0)
	var failures []error
	// A later setup failure or cancellation must preserve earlier results.
	defer func() {
		if jsonOutput {
			err = errors.Join(err, printJSON(results))
		}
		err = errors.Join(append(failures, err)...)
	}()

	// Producers (no discovers) before consumers (with discovers) so discovered
	// endpoints are up first.
	var producers, consumers []string
	for name, comp := range manifest.Components {
		if len(comp.Discovers) > 0 {
			consumers = append(consumers, name)
		} else {
			producers = append(producers, name)
		}
	}
	sort.Strings(producers)
	sort.Strings(consumers)

	for _, name := range append(producers, consumers...) {
		if err := ctx.Err(); err != nil {
			return err
		}
		comp := manifest.Components[name]
		appDir := filepath.Join(projectCwd, comp.Path)
		appCfg, err := loadComponentApp(appDir, opts)
		if err != nil {
			return fmt.Errorf("component %q: %w", name, err)
		}

		compOpts := opts
		var env []string
		if len(comp.Discovers) > 0 {
			env, err = discoveryEnv(comp, manifest, peersByComp)
			if err != nil {
				return fmt.Errorf("component %q: %w", name, err)
			}
			if len(env) > 0 {
				// Discovery env rides on CreateContainerRequest.Env, carried by the
				// registry (chunk-off) create path; force it so peers aren't dropped.
				// Peers are mesh names, so the consuming component needs a "mesh"
				// network entitlement to reach them.
				compOpts.env = env
				compOpts.chunking = chunkingOff
			}
		}

		targets := targetsByComp[name]
		switch {
		case len(targets) > 0:
			fmt.Fprintf(progress, "\n=== component %q → tags %v (%d device(s)) ===\n", name, comp.Tags, len(targets))
		case lan && central != "":
			dev, err := resolveCentralDevice(ctx, central, timeout)
			if err != nil {
				return err
			}
			fmt.Fprintf(progress, "\n=== component %q (no device matched %v) → --central %s ===\n", name, comp.Tags, deviceShortName(dev))
			targets = []fleetTarget{targetForDevice(dev)}
		case lan && len(comp.Discovers) > 0:
			fmt.Fprintf(progress, "\n=== component %q (no device matched %v) ===\n", name, comp.Tags)
			printCentralInstructions(progress, name, comp, env)
			continue
		default:
			fmt.Fprintf(os.Stderr, "  warning: no devices carry tags %v for %q; assign with 'wendy fleet group add <tag> <device>' and re-run\n", comp.Tags, name)
			continue
		}
		rows, deployErr := deployToTargets(ctx, targets, appDir, appCfg, compOpts, deploy)
		for _, row := range rows {
			row.Component = name
			results = append(results, row)
		}
		if deployErr != nil {
			failures = append(failures, fmt.Errorf("component %q: %w", name, deployErr))
			if !opts.keepGoing || ctx.Err() != nil {
				break
			}
		}
	}
	if len(failures) == 0 && !jsonOutput {
		fmt.Fprintln(progress, "\nFleet deploy complete.")
	}
	return nil
}

// loadComponentApp loads and validates the app's own wendy.json from its
// directory — the fleet manifest references the app; the app defines itself.
func loadComponentApp(appDir string, opts runOptions) (*appconfig.AppConfig, error) {
	cfgPath := filepath.Join(appDir, "wendy.json")
	missing, err := appConfigFileMissing(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("checking %s: %w", cfgPath, err)
	}
	if missing {
		return nil, fmt.Errorf("no wendy.json in app directory %s", appDir)
	}
	appCfg, err := ensureAppConfig(cfgPath, opts.yes)
	if err != nil {
		return nil, fmt.Errorf("loading %s: %w", cfgPath, err)
	}
	if err := appCfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", cfgPath, err)
	}
	return appCfg, nil
}

// discoveryEnv builds the env vars injected into a component for its declared
// discovers: each named var carries a JSON snapshot of the referenced
// component's live peer endpoints (from the devices its tags matched).
func discoveryEnv(consumer *appconfig.ComponentConfig, manifest *appconfig.FleetManifest, peers map[string][]meshPeer) ([]string, error) {
	var env []string
	for _, d := range consumer.Discovers {
		ref, ok := manifest.Components[d.Component]
		if !ok {
			return nil, fmt.Errorf("discovers references unknown component %q", d.Component)
		}
		if ref.Expose == nil {
			return nil, fmt.Errorf("discovered component %q declares no 'expose' endpoint", d.Component)
		}
		data, err := json.Marshal(computePeers(ref, peers[d.Component]))
		if err != nil {
			return nil, err
		}
		env = append(env, d.As+"="+string(data))
	}
	return env, nil
}

// computePeers turns a component's discovered peers into endpoint URLs using its
// exposed port. A peer with a known asset id is addressed over the mesh
// (device-<id>.mesh.wendy.internal), reachable LAN-direct or via cloud-relay;
// otherwise it falls back to a direct-LAN host. url is the endpoint's base
// origin; consumers append their own path (the discover contract — see the
// template dashboard's serve.py).
func computePeers(comp *appconfig.ComponentConfig, peers []meshPeer) []fleetPeer {
	tag := ""
	if len(comp.Tags) > 0 {
		tag = comp.Tags[0]
	}
	out := make([]fleetPeer, 0, len(peers))
	for _, p := range peers {
		var url string
		switch {
		case p.AssetID > 0:
			url = fmt.Sprintf("http://%s:%d", meshname.Device(p.AssetID), comp.Expose.Port)
		case p.Host != "":
			url = fmt.Sprintf("http://%s:%d", p.Host, comp.Expose.Port)
		default:
			continue // no way to address this peer
		}
		out = append(out, fleetPeer{Name: p.Name, URL: url, Group: tag, Status: "ready"})
	}
	return out
}

// resolveCentralDevice resolves --central to exactly one LAN device.
func resolveCentralDevice(ctx context.Context, name string, timeout time.Duration) (models.LANDevice, error) {
	devices, err := lanGroupDevices(ctx, name, timeout)
	if err != nil {
		return models.LANDevice{}, err
	}
	switch len(devices) {
	case 0:
		return models.LANDevice{}, fmt.Errorf("no LAN device matches --central %q", name)
	case 1:
		return devices[0], nil
	default:
		shorts := make([]string, 0, len(devices))
		for _, d := range devices {
			shorts = append(shorts, deviceShortName(d))
		}
		return models.LANDevice{}, fmt.Errorf("--central %q is ambiguous, matched %d devices (%s); name one exactly", name, len(devices), strings.Join(shorts, ", "))
	}
}

// printCentralInstructions tells the operator how to run a component themselves
// (e.g. on their laptop) when its tags matched no device and no --central given.
func printCentralInstructions(progress io.Writer, name string, comp *appconfig.ComponentConfig, env []string) {
	fmt.Fprintf(progress, "No device matched, so %q was not deployed. To run it yourself\n", name)
	fmt.Fprintf(progress, "(e.g. on this machine) from %s/, export the discovered peers first:\n\n", comp.Path)
	for _, e := range env {
		fmt.Fprintf(progress, "  export %s\n", shellQuoteEnv(e))
	}
	fmt.Fprintln(progress, "\nthen start the component's server (see its README/Dockerfile).")
}

// shellQuoteEnv renders a KEY=VALUE entry as a copy-pasteable `KEY='VALUE'`.
func shellQuoteEnv(kv string) string {
	i := strings.IndexByte(kv, '=')
	if i < 0 {
		return kv
	}
	key, val := kv[:i], kv[i+1:]
	return key + "='" + strings.ReplaceAll(val, "'", `'\''`) + "'"
}
