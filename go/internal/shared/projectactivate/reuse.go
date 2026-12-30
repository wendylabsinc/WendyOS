package projectactivate

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// AppVersion is the app_version the agent records for a deployment of
// appCfg: its wendy.json version, or "latest" when it sets none.
func AppVersion(appCfg *appconfig.AppConfig) string {
	if appCfg.Version == "" {
		return "latest"
	}
	return appCfg.Version
}

// VerifiedContainer checks a local fingerprint against the selected device.
// A nil result means the caller must use ordinary delivery. The returned
// snapshot is also the baseline for following an already-running application.
func VerifiedContainer(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, deviceKey, inputHash string) *agentpb.AppContainer {
	if ctx.Err() != nil || conn == nil || conn.ContainerService == nil || appCfg == nil || appCfg.AppID == "" || deviceKey == "" || inputHash == "" {
		return nil
	}
	// Lookup can return early on a match. Release the remaining list stream.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fp, ok := imagebuild.LoadDeployFingerprint(appCfg.AppID, deviceKey)
	if !ok || fp.InputHash != inputHash {
		return nil
	}

	// Unchanged inputs are necessary but not sufficient: the device must still
	// hold the image content we pushed last time. Without this check a skip can
	// leave the device running a stale/partial image while the CLI reports
	// success (WDY-1824) — e.g. blobs GC'd, a half-completed push, or a rebuilt
	// local base image that never changed the input hash.
	if !HasAllLayers(ctx, conn, fp.LayerDiffIDs) {
		return nil
	}

	container, err := projectready.Lookup(ctx, conn, appCfg.AppID)
	if err != nil || container == nil {
		// Device unreachable for the query or app no longer present — rebuild.
		return nil
	}
	state := container.GetRunningState()
	if state != agentpb.AppRunningState_RUNNING && container.GetAppVersion() != "" && container.GetAppVersion() != AppVersion(appCfg) {
		// Never restart a different deployment. For a running app the caller
		// follows the observed instance and keeps its actual version as baseline.
		return nil
	}

	return container
}

// HasAllLayers reports whether the device's content store still holds
// every one of diffIDs — i.e. the actual image blobs, not just a container
// record or a registry tag. It is the content check that gates every push-skip
// (WDY-1824): the local fingerprint only proves the inputs are unchanged since
// we last pushed, never that the device still has what we pushed.
//
// It is deliberately fail-closed: an empty diffID list (we never recorded what
// was deployed, so we cannot verify it), an agent too old for QueryLayers
// (Unimplemented), any RPC error, or a single missing layer all return false so
// the caller falls back to a real build+push. Only a device that confirms every
// layer is present authorizes a skip.
func HasAllLayers(ctx context.Context, conn *grpcclient.AgentConnection, diffIDs []string) bool {
	if len(diffIDs) == 0 {
		return false
	}
	present, ok := PresentLayers(ctx, conn, diffIDs)
	if !ok {
		return false
	}
	for _, id := range diffIDs {
		if id == "" || !present[id] {
			return false
		}
	}
	return true
}

// PresentLayers performs one fail-closed layer-presence query and returns
// the confirmed set. Keeping the raw set available lets multi-service planners
// batch every candidate service into one RPC instead of paying one round trip
// per service. The bool is false for old agents and all other RPC failures.
func PresentLayers(ctx context.Context, conn *grpcclient.AgentConnection, diffIDs []string) (map[string]bool, bool) {
	if len(diffIDs) == 0 || conn == nil || conn.ContainerService == nil || ctx.Err() != nil {
		return nil, false
	}
	resp, err := conn.ContainerService.QueryLayers(ctx, &agentpb.QueryLayersRequest{DiffIds: diffIDs})
	if err != nil {
		return nil, false
	}
	present := make(map[string]bool, len(resp.GetPresent()))
	for _, p := range resp.GetPresent() {
		present[p.GetDiffId()] = true
	}
	return present, true
}
