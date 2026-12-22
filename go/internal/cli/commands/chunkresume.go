package commands

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// chunkPushResumeAttempts bounds how many times pushLayersResumingTunnelDrops
// will attempt the chunk push before giving up. Each retry costs a fresh
// QueryChunks capability probe (plus whatever per-layer QueryChunks round
// trips a genuinely mid-layer drop leaves outstanding), so a small cap keeps
// a tunnel that's actually gone for good from hanging the deploy forever,
// while still covering the common case of a single drop and resume.
const chunkPushResumeAttempts = deploy.UploadAttempts

// retryableTunnelError reports whether err looks like a transport-level
// tunnel drop that reconnect-and-resume can recover from, as opposed to a
// failure the retry loop must leave alone:
//   - Unimplemented means the agent has no chunk-diff support at all; it must
//     bubble straight up so deployByChunkDiff's caller falls back to the
//     registry-push ladder instead of retrying a push that can never
//     succeed. (Same check as isUnimplementedRPCError, reused here so the two
//     stay in lockstep.)
//   - context cancellation (Canceled or DeadlineExceeded) is the user or a
//     deadline asking to stop, never a transport problem — retrying would
//     fight the cancellation instead of honoring it.
//   - imageBuildFailedError means the image never left the build stage; it
//     has nothing to do with the tunnel and reconnecting cannot help.
//
// Retryable: a gRPC Unavailable status, bare or wrapped (the transport
// reporting the tunnel is down), and an EOF-shaped stream death — io.EOF or
// io.ErrUnexpectedEOF, bare or wrapped — the shape a broken HTTP/2 stream
// surfaces as when the drop outruns the tunnel's own status framing.
func retryableTunnelError(err error) bool {
	if isImageBuildFailure(err) {
		return false
	}
	var preparation *cloudImagePrepareError
	if errors.As(err, &preparation) {
		return false
	}
	return deploy.TransportDrop(err)
}

// pushLayersResumingTunnelDrops runs pushLayersWithProgress and, when the
// connection is reconnectable (conn.Reconnect != nil — set only for cloud
// tunnels, see grpcclient.AgentConnection.Reconnect) and the failure looks
// like a tunnel drop (retryableTunnelError), reconnects and retries the push
// instead of failing the whole deploy over a mid-transfer disconnect.
//
// The retry's own QueryChunks calls see whatever the device already staged
// before the drop, so only the still-unsent bytes move again. And because
// pushLayersWithProgress builds a fresh chunkPushProgress aggregator on every
// call, the retry's own summary reports "device already has N/M chunks" —
// making the resume visible instead of silently re-diffing from zero
// (WDY-2431 tie-in).
//
// Scope is deliberately push-phase only: nothing here re-runs once
// RunContainer's Started response has been seen, so a drop after Started
// never re-triggers a redeploy. The unpack phase downstream has its own
// idle-safe keepalive (WDY-2433), so tunnel starvation there is already
// handled by a different mechanism.
//
// A stall (chunkupload.ErrStalled, from cfg's watchdog) is retried even on a
// LAN connection with no Reconnect closure at all: reconnectAgentAfterRestart
// handles both cases, the stall is remembered via rememberChunkUploadStall so
// later pushes to the same device skip straight to gzip, and the retry itself
// always uses gzip regardless of what cfg started as.
//
// Returns the *grpcclient.AgentConnection that performed the returned
// result — conn itself if the first attempt succeeded (or nothing was
// retryable), or the last reconnected connection otherwise. The caller must
// close the returned connection iff it differs from conn; connections
// reconnected away from mid-loop (neither the original conn nor the one
// finally returned) are closed here.
//
// prepareFor, when non-nil, builds the device-side image-preparation func for
// a given client. It is a factory rather than a bare imagePrepareFunc so each
// retry's PrepareImage call rides the CURRENT (possibly reconnected)
// connection instead of the one that just dropped.
//
// observe, when non-nil, receives each attempt's final push snapshot; the last
// call describes the attempt whose result is returned.
func pushLayersResumingTunnelDrops(ctx context.Context, conn *grpcclient.AgentConnection, layers []localLayer, prepareFor func(agentpb.WendyContainerServiceClient) imagePrepareFunc, cfg chunkUploadConfig, observe func(chunkPushSnapshot)) (*grpcclient.AgentConnection, []*agentpb.RunContainerLayerHeader, error) {
	var transfer chunkPushSnapshot
	var reconnectFailed bool
	upload := deploy.LayerUpload[*grpcclient.AgentConnection]{
		Push: func(ctx context.Context, cur *grpcclient.AgentConnection) ([]*agentpb.RunContainerLayerHeader, error) {
			var prepare imagePrepareFunc
			if prepareFor != nil {
				prepare = prepareFor(cur.ContainerService)
			}
			var snapshot chunkPushSnapshot
			headers, err := pushLayersWithProgress(ctx, cur.ContainerService, layers, prepare, cfg, func(snap chunkPushSnapshot) {
				snapshot = snap
				if observe != nil {
					observe(snap)
				}
			})
			// Each retry plans only the chunks still missing. Keep total traffic
			// and the largest plan so a later capability-query failure cannot
			// erase earlier upload progress. Observers still receive each attempt.
			transfer.SentBytes += snapshot.SentBytes
			transfer.PlannedBytes = max(transfer.PlannedBytes, snapshot.PlannedBytes)

			// Remember stalls even on the last attempt, when there will be no retry.
			if errors.Is(err, chunkupload.ErrStalled) {
				_ = rememberChunkUploadStall(cfg.stallKey, time.Now())
			}
			return headers, err
		},
		Retryable: func(cur *grpcclient.AgentConnection, err error) bool {
			return errors.Is(err, chunkupload.ErrStalled) || (cur.Reconnect != nil && retryableTunnelError(err))
		},
		Reconnect: func(ctx context.Context, cur *grpcclient.AgentConnection, err error, attempt int) (*grpcclient.AgentConnection, error) {
			stalled := errors.Is(err, chunkupload.ErrStalled)
			var (
				next *grpcclient.AgentConnection
				rerr error
			)
			if stalled {
				cliNotice("No chunk upload progress for %s; reconnecting and resending with gzip — chunks already staged on the device are skipped, and this device stays on gzip for %d days (delete <user cache dir>/wendy/chunk-upload-stalls.json or set WENDY_CHUNK_COMPRESSION=none to reset) (attempt %d/%d)...", cfg.stallTimeout, chunkStallMemoryDays, attempt, chunkPushResumeAttempts)
				cfg = gzipChunkUploadConfig
				next, rerr = reconnectAgentAfterRestart(ctx, cur)
			} else {
				cliNotice("Connection dropped mid-transfer (%v); reconnecting to resume — chunks already staged on the device are skipped (attempt %d/%d)...", err, attempt, chunkPushResumeAttempts)
				next, rerr = cur.Reconnect(ctx)
			}
			if rerr != nil {
				reconnectFailed = true
				if cur.IsCloudV2 && !stalled && ctx.Err() == nil {
					return nil, cloudChunkTransferError(cur.Host, transfer, err, rerr)
				}
				if stalled {
					// The reconnect failure must not swallow the stall that
					// triggered it (M3): callers (and errors.Is(err,
					// chunkupload.ErrStalled) checks) still need to see it.
					return nil, fmt.Errorf("chunk upload stalled (%w), and reconnecting failed: %v", chunkupload.ErrStalled, rerr)
				}
				return nil, fmt.Errorf("reconnecting to resume the chunk push: %w", rerr)
			}

			return next, nil
		},
	}
	cur, headers, err := upload.Upload(ctx, conn)
	if err != nil && !reconnectFailed && cur.IsCloudV2 && retryableTunnelError(err) {
		err = cloudChunkTransferError(cur.Host, transfer, err, nil)
	}
	return cur, headers, err
}
