// Package projectpush uploads OCI layers through the Wendy agent's chunk RPCs.
// The operation can resume a transfer. It never starts or restarts an app.
package projectpush

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Attempts includes the initial upload and bounds reconnect attempts.
const Attempts = deploy.UploadAttempts

// Options configures a resumable upload. The zero value is noninteractive.
// Supply Version when available to check container storage and select compression.
type Options struct {
	Version       *agentpb.GetAgentVersionResponse
	PrepareFor    func(agentpb.WendyContainerServiceClient) PrepareFunc
	StrictPrepare bool
	Observe       func(Snapshot)
	// Reconnect overrides recovery on stalled uploads and on dropped
	// connections that advertise reconnect support. Return a connection to
	// the same device, with the selected operator identity.
	Reconnect func(context.Context, *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error)
	Config    *Config
	Cache     Cache
	Stalls    StallStore

	// These hooks let interactive hosts wrap individual attempts in a renderer,
	// report retries, and attach host-specific error messages.
	Attempt       func(context.Context, agentpb.WendyContainerServiceClient, []Layer, PrepareFunc, Config, func(Snapshot)) ([]*agentpb.RunContainerLayerHeader, error)
	OnRetry       func(error, Config, int)
	RetryableDrop func(error) bool
	CloudFailure  func(string, Snapshot, error, error) error
}

func (o Options) config(conn *grpcclient.AgentConnection) Config {
	if o.Config != nil {
		return *o.Config
	}
	addr, _ := netip.ParseAddr(conn.Host)
	t := Target{Tunnel: conn.Reconnect != nil || conn.IsCloudV2, DirectLink: addr.IsLinkLocalUnicast(), OSVersion: o.Version.GetOsVersion()}
	if o.Version != nil {
		t.DeviceKey = "default"
		if pk := o.Version.GetPublicKey(); pk != "" {
			sum := sha256.Sum256([]byte(pk))
			t.DeviceKey = fmt.Sprintf("%x", sum[:8])
		}
	}
	now := time.Now()
	return ChooseConfig(os.Getenv(CompressionEnv), t, func(key string) bool { return o.Stalls.Recently(key, now) })
}

func (o Options) checkSpace(need int64) (string, error) {
	disk := o.Version.GetContainerStorage()
	if disk == nil || disk.GetTotalBytes() <= 0 || disk.GetUsedBytes() < 0 || disk.GetUsedBytes() > disk.GetTotalBytes() {
		return "", nil
	}
	free := disk.GetTotalBytes() - disk.GetUsedBytes()
	if need > free {
		return "", fmt.Errorf("insufficient device image storage: missing layers require %d bytes with %d available", need, free)
	}
	if need > free/3 {
		return "The new layers may exceed available device storage when unpacked.", nil
	}
	return "", nil
}

// prepareFailure distinguishes the prepare RPC from the upload transport.
type prepareFailure struct{ error }

func (e *prepareFailure) Unwrap() error          { return e.error }
func (*prepareFailure) ImagePreparationFailure() {}

func retryableDrop(err error) bool {
	var prep interface{ ImagePreparationFailure() }
	return !errors.As(err, &prep) && deploy.TransportDrop(err)
}

func (o Options) attempt(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []Layer, prepare PrepareFunc, cfg Config, observe func(Snapshot)) ([]*agentpb.RunContainerLayerHeader, error) {
	if run := prepare; run != nil {
		prepare = func(ctx context.Context, headers []*agentpb.RunContainerLayerHeader) error {
			if err := run(ctx, headers); err != nil {
				return &prepareFailure{err}
			}
			return nil
		}
	}
	prog := NewProgress()
	headers, err := Upload(ctx, cs, layers, prepare, UploadOptions{Config: cfg, Progress: prog, Cache: o.Cache, StrictPrepare: o.StrictPrepare, CheckSpace: o.checkSpace})
	snap := prog.Snapshot()
	snap.Compressor = cfg.Compressor
	observe(snap)
	return headers, err
}

// Default recovery uses the connection's own route when present, including
// Cloud. For a direct route, never try an unpinned peer or downgrade to plaintext.
func reconnect(ctx context.Context, cur *grpcclient.AgentConnection) (*grpcclient.AgentConnection, error) {
	if cur.Reconnect != nil {
		return cur.Reconnect(ctx)
	}
	if cur.IsCloudV2 || cur.Addr == "" || cur.DevicePinKey == "" || cur.NoSavedIdentity || !cur.IsMTLS || cur.CertInfo == nil || cur.SimulatorName != "" {
		return nil, errors.New("reconnecting this device requires its original dialer")
	}
	original, ok := cur.ObservedServerIdentity()
	if !ok {
		return nil, errors.New("cannot resume without a verified device identity")
	}
	target := agentdial.NewTarget(cur.DevicePinKey, cur.Addr)
	if target.Expected == nil || !target.Expected.SameEntity(original) {
		return nil, errors.New("cannot resume without the original saved device identity")
	}
	target.RequiresMTLS = true
	next, _, err := agentdial.WithCerts(ctx, target, []config.CertificateInfo{*cur.CertInfo})
	if err != nil {
		return nil, err
	}
	if next == nil {
		return nil, errors.New("device did not reconnect")
	}
	peer, verified := next.ObservedServerIdentity()
	if !next.IsMTLS || !verified || !peer.SameEntity(original) {
		next.Close()
		return nil, errors.New("reconnected device identity could not be verified")
	}
	return next, nil
}

// Push uploads only missing chunks and re-queries staged content after a
// transport drop. Observe receives one snapshot per attempt, including failures.
// Push borrows conn. The caller must close a different returned connection,
// even on failure. Intermediate replacement channels are closed here.
func Push(ctx context.Context, conn *grpcclient.AgentConnection, layers []Layer, opts Options) (*grpcclient.AgentConnection, []*agentpb.RunContainerLayerHeader, error) {
	if err := ctx.Err(); err != nil {
		return conn, nil, err
	}
	if conn == nil {
		return nil, nil, errors.New("missing agent connection")
	}
	if opts.Version == nil {
		opts.Version, _ = conn.CachedAgentVersion()
	}
	cfg := opts.config(conn)
	attemptPush := opts.Attempt
	if attemptPush == nil {
		attemptPush = opts.attempt
	}
	retryable := opts.RetryableDrop
	if retryable == nil {
		retryable = retryableDrop
	}
	redial := opts.Reconnect
	if redial == nil {
		redial = reconnect
	}
	var transfer Snapshot
	var reconnectFailed bool
	upload := deploy.LayerUpload[*grpcclient.AgentConnection]{
		Push: func(ctx context.Context, cur *grpcclient.AgentConnection) ([]*agentpb.RunContainerLayerHeader, error) {
			if cur.ContainerService == nil {
				return nil, errors.New("missing container service")
			}
			var prepare PrepareFunc
			if opts.PrepareFor != nil {
				prepare = opts.PrepareFor(cur.ContainerService)
			}
			if opts.StrictPrepare && prepare == nil {
				if opts.Observe != nil {
					opts.Observe(Snapshot{Compressor: cfg.Compressor})
				}
				return nil, errMissingPrepare
			}
			var snapshot Snapshot
			headers, err := attemptPush(ctx, cur.ContainerService, layers, prepare, cfg, func(snap Snapshot) {
				snapshot = snap
				if opts.Observe != nil {
					opts.Observe(snap)
				}
			})
			// Each retry plans only the chunks still missing. Keep total traffic
			// and the largest plan so a later capability-query failure cannot
			// erase earlier upload progress. Observers still receive each attempt.
			transfer.SentBytes += snapshot.SentBytes
			transfer.PlannedBytes = max(transfer.PlannedBytes, snapshot.PlannedBytes)

			// Remember stalls even on the last attempt, when there will be no retry.
			if errors.Is(err, chunkupload.ErrStalled) {
				_ = opts.Stalls.Remember(cfg.StallKey, time.Now())
			}
			return headers, err
		},
		Retryable: func(cur *grpcclient.AgentConnection, err error) bool {
			return errors.Is(err, chunkupload.ErrStalled) || (cur.Reconnect != nil && retryable(err))
		},
		Reconnect: func(ctx context.Context, cur *grpcclient.AgentConnection, err error, attempt int) (*grpcclient.AgentConnection, error) {
			stalled := errors.Is(err, chunkupload.ErrStalled)
			if opts.OnRetry != nil {
				opts.OnRetry(err, cfg, attempt)
			}
			if stalled {
				cfg = gzipConfig
			}
			next, rerr := redial(ctx, cur)
			if next == nil && rerr == nil {
				rerr = errors.New("reconnect returned no agent connection")
			}
			if rerr != nil {
				reconnectFailed = true
				if cur.IsCloudV2 && !stalled && ctx.Err() == nil {
					if opts.CloudFailure != nil {
						return nil, opts.CloudFailure(cur.Host, transfer, err, rerr)
					}
					return nil, errors.Join(err, rerr)
				}
				if stalled {
					// The reconnect failure must not swallow the stall that
					// triggered it (M3): callers (and errors.Is(err,
					// chunkupload.ErrStalled) checks) still need to see it.
					return nil, fmt.Errorf("chunk upload stalled (%w), and reconnecting failed: %w", chunkupload.ErrStalled, rerr)
				}
				return nil, fmt.Errorf("reconnecting to resume the chunk push: %w", rerr)
			}

			return next, nil
		},
	}
	cur, headers, err := upload.Upload(ctx, conn)
	if opts.CloudFailure != nil && err != nil && !reconnectFailed && cur.IsCloudV2 && retryable(err) {
		err = opts.CloudFailure(cur.Host, transfer, err, nil)
	}
	return cur, headers, err
}
