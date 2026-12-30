package agentupgrade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// RestartOptions controls how long to wait for the agent to become reachable.
type RestartOptions struct {
	InitialDelay time.Duration
	Timeout      time.Duration
	PollInterval time.Duration
}

const (
	DefaultRestartInitialDelay      = time.Second
	DefaultRestartTimeout           = 20 * time.Second
	defaultAgentRestartPollInterval = time.Second

	// DarwinRestartTimeout gives the Mac agent longer than a Linux
	// systemd unit swap: it unzips the app-bundle zip, codesign-verifies it,
	// atomically swaps it in, and relaunches a GUI app.
	DarwinRestartTimeout = 60 * time.Second
)

// RestartTimeoutFor returns how long to wait for
// the agent to come back after an upload, based on the device's reported OS.
func RestartTimeoutFor(osName string) time.Duration {
	if strings.EqualFold(osName, "darwin") {
		return DarwinRestartTimeout
	}
	return DefaultRestartTimeout
}

// VersionMatches reports whether the version an agent reports after an
// update proves the upload landed: the expected release version or anything
// newer counts. An empty expectation (local uploads have no release
// version) cannot be verified and is accepted.
func VersionMatches(reported, expected string) bool {
	if expected == "" {
		return true
	}
	if reported == "" {
		return false
	}
	// CompareVersions ranks dev builds newest, but a device still reporting
	// a dev build after a RELEASE upload means the swap did not land — the
	// vacuous pass would hide exactly the silent no-op this check exists
	// for. A dev expectation (a workflow_dispatch publish can stamp a -dev
	// version into the manifest) legitimately produces a dev report.
	if version.IsDev(reported) && !version.IsDev(expected) {
		return false
	}
	return version.CompareVersions(reported, expected) >= 0
}

// VerifyOptions bounds VerifyAfterUpdate's retry window for
// transient RPC errors on a freshly restarted agent. Zero values select the
// defaults.
type VerifyOptions struct {
	Timeout      time.Duration
	PollInterval time.Duration
	// RequireHash refuses the version-only fallback. macOS uses this because
	// its executable digest is what proves a new process started, even
	// when two dev bundles carry the same version string.
	RequireHash bool
}

const (
	defaultAgentVerifyTimeout      = 15 * time.Second
	defaultAgentVerifyPollInterval = 2 * time.Second
)

// evaluateAgentUpdateOutcome judges what a freshly restarted agent reports
// against what the update uploaded. A reported binary hash compared to the
// uploaded one is definitive in both directions — it is what makes dev pushes
// provable, since dev builds share identical version strings. Version
// comparison is only the fallback for agents that cannot report a hash. When
// requireHash is true (macOS), an empty hash means the old process or a broken
// replacement answered and is not accepted.
func evaluateAgentUpdateOutcome(resp *agentpb.GetAgentVersionResponse, uploadedSHA256, expectedVersion string, requireHash bool) error {
	reportedHash := resp.GetBinarySha256()
	if reportedHash != "" && uploadedSHA256 != "" {
		if strings.EqualFold(reportedHash, uploadedSHA256) {
			return nil
		}
		return fmt.Errorf("the device is not running the binary that was uploaded "+
			"(running sha256 %s, uploaded %s); the update did not apply",
			reportedHash, uploadedSHA256)
	}
	if requireHash {
		return fmt.Errorf("the updated agent did not report its executable hash; restart was not verified")
	}
	if VersionMatches(resp.GetVersion(), expectedVersion) {
		return nil
	}
	return fmt.Errorf("the device still reports agent %s after the update (expected %s); "+
		"the update did not apply",
		resp.GetVersion(), expectedVersion)
}

// VerifyResult is what VerifyAfterUpdate learned about the agent
// that answered. HashVerified reports whether the running binary's hash was
// actually compared and matched — callers must not claim cryptographic proof
// without it, since a hash-less pre-hash agent can pass the version fallback.
type VerifyResult struct {
	Version      string
	HashVerified bool
	// Note replaces the usual outcome message, e.g. when nothing needed re-applying.
	Note string
}

// VerificationError reports a running agent that did not match the upload.
type VerificationError struct{ cause error }

func (e *VerificationError) Error() string { return e.cause.Error() }
func (e *VerificationError) Unwrap() error { return e.cause }

// VerifyAfterUpdate polls GetAgentVersion on the freshly restarted agent
// and returns what it reports, with evaluateAgentUpdateOutcome's verdict as
// the error. Both RPC errors AND failing verdicts are retried within the
// window: an agent can accept connections a beat before it serves, and the
// first reconnect can land on the still-alive OLD agent (it exits ~500ms
// after committing, longer on darwin), whose response would mis-verdict a
// successful update. Only the window expiring makes a verdict final.
// uploadedSHA256 and expectedVersion may each be empty when unknown.
func VerifyAfterUpdate(ctx context.Context, agentService agentpb.WendyAgentServiceClient, uploadedSHA256, expectedVersion string, opts VerifyOptions) (VerifyResult, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultAgentVerifyTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultAgentVerifyPollInterval
	}

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	var lastRPCErr, lastVerdictErr error
	for {
		resp, err := agentService.GetAgentVersion(waitCtx, &agentpb.GetAgentVersionRequest{})
		if err == nil {
			if verdict := evaluateAgentUpdateOutcome(resp, uploadedSHA256, expectedVersion, opts.RequireHash); verdict != nil {
				lastVerdictErr = verdict
			} else {
				return VerifyResult{
					Version:      resp.GetVersion(),
					HashVerified: uploadedSHA256 != "" && resp.GetBinarySha256() != "",
				}, nil
			}
		} else {
			lastRPCErr = err
		}
		if waitCtx.Err() != nil {
			break
		}
		if err := SleepContext(waitCtx, opts.PollInterval); err != nil {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, err
	}
	if lastVerdictErr != nil {
		return VerifyResult{}, &VerificationError{cause: lastVerdictErr}
	}
	return VerifyResult{}, fmt.Errorf("could not verify the updated agent: %w", lastRPCErr)
}

// WaitForRestart retries a target-bound connection after a successful upload.
func WaitForRestart(ctx context.Context, reconnect func(context.Context) (*grpcclient.AgentConnection, error), opts RestartOptions) (*grpcclient.AgentConnection, error) {
	if opts.InitialDelay <= 0 {
		opts.InitialDelay = DefaultRestartInitialDelay
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultRestartTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultAgentRestartPollInterval
	}

	if err := SleepContext(ctx, opts.InitialDelay); err != nil {
		return nil, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	var lastErr error
	for {
		conn, err := reconnect(waitCtx)
		if err == nil {
			return conn, nil
		}
		lastErr = err

		if waitCtx.Err() != nil {
			break
		}
		if err := SleepContext(waitCtx, opts.PollInterval); err != nil {
			break
		}
	}

	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if lastErr != nil {
		return nil, fmt.Errorf("agent did not become reachable after update: %w", lastErr)
	}
	return nil, fmt.Errorf("agent did not become reachable after update: %w", waitCtx.Err())
}

// SleepContext waits for a restart delay or the caller's cancellation.
func SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
