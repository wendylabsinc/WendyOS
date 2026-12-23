package commands

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
)

func stopConnectionRecovery(err error) bool {
	var org agentdial.OrgMismatchDeviceError
	var identity *certs.IdentityMismatchError
	var pin certs.BlockingPinError
	return errors.Is(err, context.Canceled) || errors.Is(err, ErrUserCancelled) ||
		agentdial.IsProfileReadError(err) || errors.Is(err, certs.ErrExpectedDeviceIdentity) ||
		errors.Is(err, agentdial.ErrDeviceIdentityRefused) || errors.As(err, &org) ||
		errors.As(err, &identity) || errors.As(err, &pin)
}

// Both direct-device entry points use this sequence; a picker selection runs
// its clock half (connectPickedLANDevice). The caller supplies a retry of the
// same endpoint and pin key; recovery never selects another target. device
// names the target in what recovery prints; empty means "the device".
func recoverAgentConnection(ctx context.Context, device string, nonInteractive bool, cause error, retry func() (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stopConnectionRecovery(cause) {
		return nil, cause
	}
	if !agentdial.IsCertRefreshableError(cause) {
		conn, err := recoverRejectedHandshake(ctx, device, cause, retry)
		if err == nil {
			return conn, nil
		}
		cause = err
	}
	return offerCertRefreshAndRetry(ctx, nonInteractive, cause, retry)
}

// recoverRejectedHandshake is the recovery a refused handshake gets without
// asking: renewing an expired login, or else correcting the device clock. Both
// entry points and a picker selection use it. An expired login never gets a
// time proof: the device refused a certificate that has expired by this
// computer's own clock, and the device clock cannot change that.
func recoverRejectedHandshake(ctx context.Context, device string, cause error, retry func() (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	if login := agentdial.ExpiredLoginFrom(cause); login != nil {
		conn, err, retried := renewExpiredLoginAndRetry(ctx, login, cause, retry)
		if !retried || err == nil || ctx.Err() != nil {
			return conn, err
		}
		// Renewed, and the device still refused. That failure has its own
		// evidence now that the certificate is current; diagnose it as usual.
		cause = err
	}
	return autoSyncTimeAndRetry(ctx, device, cause, retry)
}

func offerCertRefreshAndRetry(ctx context.Context, nonInteractive bool, cause error, retry func() (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stopConnectionRecovery(cause) {
		return nil, cause
	}
	reason := agentdial.CertificateRefreshReason(cause)
	if reason == "" {
		return nil, cause
	}
	fmt.Fprintln(os.Stderr, reason)
	// Renewing the current context cannot fix a certificate another context
	// holds, or one whose context is unknown, and would spend its refresh
	// token (WDY-3864).
	var rejection agentdial.TLSHandshakeRejectedError
	if errors.As(cause, &rejection) && rejection.SwitchStep != "" {
		fmt.Fprintln(os.Stderr, rejection.SwitchStep)
		return nil, cause
	}
	// An OIDC sign-in supplies issuance authority independently of the old
	// leaf. This path also works in scripts; diagnostics stay on stderr.
	// SECURITY: Silent recovery, including scripts, is authorized by the
	// scoped AAA exception recorded in organization docs/aaa.md (2026-10-21).
	// PKI owns certificate issuance and its authority-event audit (AAA
	// sections 5.2 and 12); optional CLI telemetry adds no issuance authority.
	cfg, loadErr := config.Load()
	if loadErr != nil {
		return nil, errors.Join(cause, loadErr)
	}
	current, resolveErr := config.ResolveAuth(cfg, "", nil)
	if resolveErr == nil && current.OAuthIssuer != "" && current.ServiceAccount == "" {
		previous := ""
		if len(current.Certificates) > 0 {
			previous = current.Certificates[0].PemCertificate
		}
		if err := prepareDefaultCloudCertificate(ctx, current); err != nil {
			return nil, errors.Join(cause, err)
		}
		if len(current.Certificates) == 0 || current.Certificates[0].PemCertificate == previous {
			return nil, cause
		}
		conn, err := retry()
		if err != nil {
			fmt.Fprintln(os.Stderr, "Certificates refreshed, but the connection retry failed.")
			return nil, err
		}
		fmt.Fprintln(os.Stderr, "Connected after refreshing client certificates.")
		return conn, nil
	}
	if nonInteractive || jsonOutput || !isInteractiveTerminal() {
		return nil, cause
	}
	if !confirmFn("Refresh certificates and retry?") {
		return nil, cause
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := refreshCurrentCertsFn(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fmt.Fprintf(os.Stderr, "Certificate refresh failed: %v\n", err)
		return nil, cause
	}
	conn, err := retry()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Certificates refreshed, but the connection retry failed.")
		return nil, err
	}
	fmt.Fprintln(os.Stderr, "Connected after refreshing client certificates.")
	return conn, nil
}

// clockSkewSyncTimeout bounds each send of the proof. The first one includes
// the Roughtime query; later ones reuse the proof this process already holds.
const clockSkewSyncTimeout = 5 * time.Second

// clockSkewRetryDelays are the waits before each connection retry after the
// proof is sent. Nothing acknowledges the multicast proof, so the only
// confirmation the CLI can get is the device accepting the handshake it
// rejected. One datagram and one retry 1.5s later gave up on any proof that
// was lost or arrived before the agent had joined the group on that link. The
// agent rejoins the group on every interface every 5s
// (agent/timesync.multicastRefreshInterval), so the schedule spans two
// refreshes and the proof is sent again before every retry.
var clockSkewRetryDelays = []time.Duration{1500 * time.Millisecond, 3 * time.Second, 6 * time.Second}

// errNoTimeProof marks a proof this computer could not get, as opposed to
// one it could not send.
var errNoTimeProof = errors.New("no time proof")

var broadcastTimeFn = func(ctx context.Context) error {
	if _, _, err := timeproof.FetchProofPacket(ctx); err != nil {
		return fmt.Errorf("%w: %w", errNoTimeProof, err)
	}
	// Reuses the proof fetched above.
	_, err := timeproof.BroadcastTime(ctx)
	return err
}

// proofFromCacheFn reports whether the proof sent came from the on-disk cache
// (no time server answered) and its age. Indirected for tests.
var proofFromCacheFn = timeproof.ProofFromCache

// Waiting for multicast delivery must not delay cancellation or start a new
// connection attempt after the caller's deadline has expired.
var waitForTimeProofFn = func(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// One recovery attempt (a bounded series of sends and retries) per CLI
// invocation, even when multiple targets fail.
var clockSkewSyncAttempted bool

// hostProofStep is the remedy when this computer, not the device, lacks a
// current time: no proof could be fetched, or only a saved one was sent.
const hostProofStep = "Connect this computer to the internet so it can fetch a fresh time proof, then retry."

// clockDetailsStep matches tlsRecoveryNextSteps, so JSON mode lists it once.
const clockDetailsStep = "For connection details rerun with WENDY_TLS_DEBUG=1."

// clockRecoveryError is a failed clock fix, shown as one line and a next
// step. The wrapped dial error still sets the exit status and JSON code.
type clockRecoveryError struct {
	cause    error
	headline string
	next     string
}

func (e *clockRecoveryError) Error() string {
	return e.headline + "\n  " + e.next + "\n  " + clockDetailsStep
}

func (e *clockRecoveryError) Unwrap() error { return e.cause }

func (e *clockRecoveryError) NextSteps() []string { return []string{e.next, clockDetailsStep} }

func (e *clockRecoveryError) CLIMessage() string {
	return tui.ErrorMessage(e.headline) + "\n" +
		tui.Dim("→ Next:") + " " + strings.ToLower(e.next[:1]) + e.next[1:] + "\n" +
		tui.Dim("  Details: rerun with WENDY_TLS_DEBUG=1")
}

// recoveryDeviceName names the target: name, else the host dialled.
func recoveryDeviceName(name, addr string) string {
	if name != "" {
		return name
	}
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func autoSyncTimeAndRetry(ctx context.Context, device string, cause error, retry func() (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// A rejection with local evidence against our own certificate (expired by
	// this computer's clock, no clientAuth) is not a device clock problem. The
	// named path filters it before calling here; the picker does not.
	if stopConnectionRecovery(cause) || !agentdial.IsClockSkewSuspectError(cause) || agentdial.ExpiredLoginFrom(cause) != nil || agentdial.IsCertRefreshableError(cause) || clockSkewSyncAttempted {
		return nil, cause
	}
	clockSkewSyncAttempted = true
	subject, object := device, device
	if device == "" {
		subject, object = "The device", "the device"
	}
	deviceStep := "Connect " + object + " to the internet (Ethernet is simplest) so it can set its clock, then retry."
	fmt.Fprintln(os.Stderr, tui.WarningMessage(subject+" rejected the connection. Its clock looks wrong."))
	syncCtx, cancel := context.WithTimeout(ctx, clockSkewSyncTimeout)
	syncErr := broadcastTimeFn(syncCtx)
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(syncErr, errNoTimeProof) {
		if os.Getenv("WENDY_TLS_DEBUG") != "" {
			fmt.Fprintf(os.Stderr, "[tls-debug] %v\n", syncErr)
		}
		return nil, &clockRecoveryError{cause: cause, next: hostProofStep,
			headline: "Could not get a time proof for " + object + ". Its clock is still wrong."}
	}
	if syncErr != nil {
		return nil, &clockRecoveryError{cause: cause, next: deviceStep,
			headline: "Could not send " + object + " a time proof: " + strings.ReplaceAll(syncErr.Error(), "\n", "; ")}
	}
	cached, age := proofFromCacheFn()
	if cached {
		fmt.Fprintln(os.Stderr, tui.Dim("  Sending it a time proof saved "+formatInstallDuration(age)+" ago (no time server answered)…"))
	} else {
		fmt.Fprintln(os.Stderr, tui.Dim("  Sending it a signed time proof…"))
	}
	for i, delay := range clockSkewRetryDelays {
		if i > 0 {
			// The proof is one unacknowledged datagram per interface. Send it
			// again: the agent may have joined the group since the last one.
			sendCtx, cancel := context.WithTimeout(ctx, clockSkewSyncTimeout)
			_ = broadcastTimeFn(sendCtx)
			cancel()
		}
		if err := waitForTimeProofFn(ctx, delay); err != nil {
			return nil, err
		}
		conn, err := retry()
		if err == nil {
			installDone(os.Stderr, "Sent it a signed time proof. Connected.")
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
		if stopConnectionRecovery(err) || !agentdial.IsClockSkewSuspectError(err) || agentdial.ExpiredLoginFrom(err) != nil || agentdial.IsCertRefreshableError(err) {
			// The device now fails for another reason, which its error explains.
			fmt.Fprintln(os.Stderr, tui.Dim("  Sent the time proof, but the connection failed for another reason."))
			return nil, err
		}
		cause = err
	}
	next := deviceStep
	if cached {
		next = hostProofStep
	}
	return nil, &clockRecoveryError{cause: cause, next: next,
		headline: subject + " still rejects the connection. Its clock is still wrong."}
}
