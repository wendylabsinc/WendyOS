package osupdate

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// The engine probe alone can take ten seconds. Give it a separate RPC
// budget so even an unresponsive updater cannot starve the version query.
func readStatus(ctx context.Context, client agentpb.WendyAgentServiceClient) (*agentpb.GetOSUpdateStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return client.GetOSUpdateStatus(ctx, &agentpb.GetOSUpdateStatusRequest{IncludeEngineStatus: true})
}

// ReadBaseline records the current slot and previous result timestamp before
// installing an update. Supply the running OS version even when the device
// lacks the status RPC. Callers may continue with the partial baseline.
func ReadBaseline(ctx context.Context, client agentpb.WendyAgentServiceClient, version string) (Baseline, error) {
	baseline := Baseline{PreVersion: version}
	resp, err := readStatus(ctx, client)
	if err != nil {
		return baseline, err
	}
	baseline.BootedSlot = resp.GetEngineStatus().GetCurrentSlot()
	if resp.GetHasResult() {
		baseline.ResultAtUnix = resp.GetCreatedAtUnix()
	}
	return baseline, nil
}

// ClearsRecord checks whether the installing agent supports removing the
// previous status record on install. A transport failure establishes nothing.
func ClearsRecord(ctx context.Context, client agentpb.WendyAgentServiceClient) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := client.GetOSUpdateStatus(ctx, &agentpb.GetOSUpdateStatusRequest{})
	return err == nil
}

// Monitor observes a single authenticated target across reboots. Dial must
// reconnect to that target without discovery or user interaction. Each
// successful call returns a client and a closer owned by the monitor.
type Monitor struct {
	Dial func(context.Context) (agentpb.WendyAgentServiceClient, io.Closer, error)
	// IdentityRefused is the dialer's non-retryable device identity error.
	IdentityRefused error
	// OnlineDialTimeout allows longer reconnects through relays. Default 3s.
	OnlineDialTimeout time.Duration
}

var errMissingDial = errors.New("OS update monitor requires a target-specific dialer")

func (m Monitor) refused(err error) bool {
	return err != nil && m.IdentityRefused != nil && errors.Is(err, m.IdentityRefused)
}

func wait(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return ctx.Err()
	}
}

// WaitOnline waits for the rebooting device to serve a version RPC. The
// caller sets a deadline covering both the reboot and any automatic rollback.
// Responsiveness alone cannot establish whether the new image stuck.
func (m Monitor) WaitOnline(ctx context.Context) error {
	if m.Dial == nil {
		return errMissingDial
	}
	if err := wait(ctx, 5*time.Second); err != nil {
		return err
	}
	timeout := m.OnlineDialTimeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	for {
		dialCtx, cancel := context.WithTimeout(ctx, timeout)
		client, closer, err := m.Dial(dialCtx)
		cancel()
		if err == nil {
			probe, stop := context.WithTimeout(ctx, 3*time.Second)
			_, err = client.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
			stop()
			closer.Close()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || m.refused(err) {
			return err
		}
		if err := wait(ctx, 3*time.Second); err != nil {
			return err
		}
	}
}

// RunningVersion queries a new connection for the version after reboot.
// It retries transient failures for 30 seconds, allowing an in-flight
// probe to finish.
func (m Monitor) RunningVersion(ctx context.Context) (*agentpb.GetAgentVersionResponse, error) {
	if m.Dial == nil {
		return nil, errMissingDial
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		client, closer, err := m.Dial(probe)
		var version *agentpb.GetAgentVersionResponse
		if err == nil {
			version, err = client.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
			closer.Close()
		}
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return version, nil
		}
		if m.refused(err) || time.Now().After(deadline) {
			return nil, err
		}
		if err := wait(ctx, 2*time.Second); err != nil {
			return nil, err
		}
	}
}

// AwaitOutcome polls until the boot gate publishes a verdict, an independent
// slot switch proves a same-version install, or the polling window expires.
// Only cancellation and identity refusal abort observation. Inspect Outcome
// for failed updates and weaker version-only evidence even when err is nil.
func (m Monitor) AwaitOutcome(ctx context.Context, b Baseline) (Result, error) {
	if m.Dial == nil {
		return Result{}, errMissingDial
	}
	// A delegated boot commit can take up to 60 seconds.
	deadline := time.Now().Add(75 * time.Second)
	for {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		client, closer, rpcErr := m.Dial(dialCtx)
		cancel()
		var resp *agentpb.GetOSUpdateStatusResponse
		var version *agentpb.GetAgentVersionResponse
		var versionErr error
		if rpcErr == nil {
			resp, rpcErr = readStatus(ctx, client)
			if ctx.Err() == nil && !m.refused(rpcErr) {
				probe, stop := context.WithTimeout(ctx, 5*time.Second)
				version, versionErr = client.GetAgentVersion(probe, &agentpb.GetAgentVersionRequest{})
				stop()
				if versionErr != nil {
					version = nil
				}
			}
			closer.Close()
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if m.refused(rpcErr) {
			return Result{}, rpcErr
		}
		if m.refused(versionErr) {
			return Result{}, versionErr
		}
		now := time.Now()
		result := b.Assess(resp, rpcErr, version, now)
		result.VersionErr = versionErr
		if !result.ShouldPoll() || now.After(deadline) {
			return result, nil
		}
		if err := wait(ctx, 2*time.Second); err != nil {
			return Result{}, err
		}
	}
}
