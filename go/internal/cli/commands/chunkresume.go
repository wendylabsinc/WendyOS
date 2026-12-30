package commands

import (
	"context"
	"errors"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"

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

// Keep progress rendering and actionable failure messages in the CLI.
func pushLayersResumingTunnelDrops(ctx context.Context, conn *grpcclient.AgentConnection, layers []imagebuild.LocalLayer, prepareFor func(agentpb.WendyContainerServiceClient) imagePrepareFunc, cfg chunkUploadConfig, observe func(chunkPushSnapshot)) (*grpcclient.AgentConnection, []*agentpb.RunContainerLayerHeader, error) {
	options := cliLayerPushOptions(cfg, observe)
	options.PrepareFor = prepareFor
	return projectpush.Push(ctx, conn, layers, options)
}
func cliLayerPushOptions(cfg chunkUploadConfig, observe func(chunkPushSnapshot)) projectpush.Options {
	config := cfg.shared()
	return projectpush.Options{
		Config: &config, Stalls: projectpush.StallStore(chunkStallTestDir),
		Observe: func(s projectpush.Snapshot) {
			if observe != nil {
				observe(chunkPushSnapshot(s))
			}
		},
		Attempt: func(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, cfg projectpush.Config, observe func(projectpush.Snapshot)) ([]*agentpb.RunContainerLayerHeader, error) {
			return pushLayersWithProgress(ctx, cs, layers, prepare, localUploadConfig(cfg), func(s chunkPushSnapshot) { observe(projectpush.Snapshot(s)) })
		},
		RetryableDrop: retryableTunnelError,
		Reconnect:     reconnectAgentAfterRestart,
		CloudFailure: func(host string, s projectpush.Snapshot, uploadErr, reconnectErr error) error {
			return cloudChunkTransferError(host, chunkPushSnapshot(s), uploadErr, reconnectErr)
		},
		OnRetry: func(err error, cfg projectpush.Config, attempt int) {
			if errors.Is(err, chunkupload.ErrStalled) {
				cliNotice("No chunk upload progress for %s; reconnecting and resending with gzip — chunks already staged on the device are skipped, and this device stays on gzip for %d days (delete <user cache dir>/wendy/chunk-upload-stalls.json or set WENDY_CHUNK_COMPRESSION=none to reset) (attempt %d/%d)...", cfg.StallTimeout, chunkStallMemoryDays, attempt, chunkPushResumeAttempts)
			} else {
				cliNotice("Connection dropped mid-transfer (%v); reconnecting to resume — chunks already staged on the device are skipped (attempt %d/%d)...", err, attempt, chunkPushResumeAttempts)
			}
		},
	}
}
