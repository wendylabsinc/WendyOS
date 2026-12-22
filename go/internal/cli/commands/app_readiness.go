package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Tests may shorten the interval without changing shared host defaults.
var waitReadyPollInterval = time.Second

type waitReadyOutcome = projectready.Outcome

const (
	waitReadyStatusReady   = projectready.StatusReady
	waitReadyStatusRunning = projectready.StatusRunning
	waitReadyStatusCrashed = projectready.StatusCrashed
	waitReadyStatusFailed  = projectready.StatusFailed
	readinessPassed        = projectready.Passed
	readinessNotChecked    = projectready.NotChecked
	readinessFailed        = projectready.Failed
)

// waitForAppReady keeps the original restart count for already-running apps.
func waitForAppReady(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, opts runOptions, base appBaseline) waitReadyOutcome {
	return waitForGatedAppReady(ctx, conn, appCfg, opts, base, nil)
}

// Attached runs also track task exit and replacement by another deployment.
func waitForGatedAppReady(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, opts runOptions, base appBaseline, target *gateTarget) waitReadyOutcome {
	wait := projectready.WaitOptions{
		Timeout:      opts.readinessTimeout,
		Baseline:     base.failures,
		PollInterval: waitReadyPollInterval,
		Progress: func(p projectready.Progress) {
			switch {
			case p.Address != "":
				cliLogln("Waiting up to %s for %s to accept connections on %s...", p.Limit, containerDisplayName(appCfg), tui.Value(p.Address))
			case p.HasProbe && p.AgentSocket:
				cliLogln("Not checking readiness from here: wendy reaches the device agent through its local socket (WENDY_AGENT_SOCKET) and has no address to probe the app at. Confirming %s stays running for %s instead...", containerDisplayName(appCfg), p.Limit)
			case p.HasProbe:
				cliLogln("Not checking readiness from this machine: the device is connected through Wendy Cloud, Wendy Mesh is not active, and its LAN address is not reachable from here. Confirming %s stays running for %s instead...", containerDisplayName(appCfg), p.Limit)
			default:
				cliLogln("No readiness probe configured; confirming %s stays running for %s...", containerDisplayName(appCfg), p.Limit)
			}
		},
	}
	if target != nil {
		wait.Ended = target.taskEnded
		wait.Observe = func(c *agentpb.AppContainer) { target.base = target.base.seeing(c) }
		wait.Foreign = func(c *agentpb.AppContainer, taskEnded bool) appVerdict { return target.foreign(c, taskEnded) }
	}
	return runRoutes().Wait(ctx, conn, appCfg, wait)
}

func waitReadyDevice(conn *grpcclient.AgentConnection) string { return projectready.Device(conn) }

// reportWaitReadyOutcome prints a successful outcome's status line on stderr
// (failures are the run's returned error). A detached run also prints the app
// URL and, in JSON mode, the outcome as exactly one JSON object on stdout —
// failures included — and records that in ctx (markWaitReadyOutcomePrinted).
func reportWaitReadyOutcome(ctx context.Context, appCfg *appconfig.AppConfig, out waitReadyOutcome, detached bool) {
	switch out.Status {
	case waitReadyStatusReady:
		cliSuccess("Application %s is ready.", containerDisplayName(appCfg))
		if detached && out.URL != "" {
			cliLogln("App reachable at %s", tui.Value(out.URL))
		}
	case waitReadyStatusRunning:
		cliSuccess("Application %s is running (readiness not checked from this machine).", containerDisplayName(appCfg))
	}
	if detached && jsonOutput {
		_ = json.NewEncoder(os.Stdout).Encode(out)
		markWaitReadyOutcomePrinted(ctx)
	}
}

// waitReadyAfterDetachedStart runs --wait-ready for a detached run whose
// container the agent just confirmed started (base: startedAppBaseline), or
// that the no-change fast path found already running (base:
// observedAppBaseline of the record it found), reports the outcome, and
// returns the run's error. A caller holding the start stream drains it meanwhile
// (drainDetachedStartOutput). An interrupted wait prints no outcome and leaves
// the app running; runWithInterruptChannel turns Ctrl-C into exit 0 and
// SIGTERM into errTerminated.
func waitReadyAfterDetachedStart(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, opts runOptions, base appBaseline) error {
	out := waitForAppReady(ctx, conn, appCfg, opts, base)
	if out.Status == "" {
		noteInterruptedApp(ctx, appCfg.ContainerName(), interruptedAppLeftRunning, nil)
		return out.Err
	}
	if opts.issueReceipt != nil {
		opts.issueReceipt(out.Receipt())
	} else {
		reportWaitReadyOutcome(ctx, appCfg, out, true)
	}
	return out.Err
}

// drainDetachedStartOutput reads and discards a detached run's start stream
// (RunContainer or StartContainer) in the background until it ends (io.EOF or
// an error). A --wait-ready wait outlives the Started acknowledgement by up to
// the probe deadline while the app keeps printing into that stream; an agent
// that applies backpressure to an unread stream could otherwise block a
// chatty app into a false readiness_timeout. It does not cancel the stream:
// that is the run's context, so, as without the wait, the stream ends when
// the app exits or the process does. A variable so tests can see whether a
// run drains.
var drainDetachedStartOutput = func(stream containerOutputStream) {
	go deploy.Drain(stream)
}

// readinessGate is --wait-ready for an attached run: the check runs beside the
// session while logs stream. A failure is recorded and, with stopOnFailure
// (the run started the app), the app stopped, which ends the agent's output
// stream so the attached loop returns Err(). A run that only follows an app it
// did not start leaves the app alone and watches finished() instead: a
// host-side failure can be the network's (a firewall or VPN), and a stop
// would keep the app down across reboots. A stop is also skipped when the
// device shows no task of the app (appStoppable). Before failing, the gate
// makes sure another deployment did not replace the app meanwhile
// (gateAppReplaced): if it did, the gate records Replaced() instead — no
// failure and no stop, since the app on the device is the other deployment's
// — and the caller reports it (noteAppReplaced) and succeeds. When the gate
// cannot tell because the device did not report how the app exited
// (appExitUnreported), it fails as not_ready without a stop. For a follow,
// Replaced() also covers a crash verdict whose recorded exit does not stand
// (followedExitStands) and appExitUnreported; the follow reports any of them
// with noteFollowedAppEnded.
// A pass launches the host-side postStart work via onReady, whose hook
// runner skips its own probe (hostReadinessConfirmed); when the run's own
// task has ended by then, the gate first makes sure the app that passed is
// not a replacement. The nil gate (no --wait-ready) is valid: Err returns
// nil, Replaced false, wait returns at once, and finished never fires.
//
// When the app's output ends on its own (it exited), callers wait for the gate
// before reading Err and before cancelling its context: the gate checks the
// app at once (gateTarget.taskEnded) and records whether it became ready
// before it exited — a clean exit inside the wait is a failure too — or was
// replaced. Interrupts and broken streams cancel it first; it then stands
// down without an outcome or a stop.
type readinessGate struct {
	mu       sync.Mutex
	err      error
	replaced bool
	done     chan struct{}
}

// gateTarget is what a readiness gate knows about the app it checks.
type gateTarget struct {
	// stopOnFailure: the run started the app, so a failure stops it.
	stopOnFailure bool
	// base is the app's baseline: startedAppBaseline for a run that started
	// it, the follow's baseline otherwise.
	base appBaseline
	// taskEnded is closed once the run's own output stream has ended
	// (io.EOF), which the agent does when the task this run started exits.
	// nil for a run with no such stream (a follow).
	taskEnded <-chan struct{}
}

func startReadinessGate(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, opts runOptions, target gateTarget, onReady func()) *readinessGate {
	g := &readinessGate{done: make(chan struct{})}
	go func() {
		defer close(g.done)
		out := waitForGatedAppReady(ctx, conn, appCfg, opts, target.base, &target)
		if ctx.Err() != nil {
			return // the session ended first; its own teardown decides the outcome
		}
		verdict, stoppable := out.Verdict, true
		if verdict == appOwn && (out.Err != nil || target.ended()) {
			// Fail and stop — or, once the run's task has ended, run the
			// host-side hooks — only for an app that is still this run's.
			var evidence, last *agentpb.AppContainer
			var err error
			verdict, stoppable, evidence, last, err = gateAppReplaced(ctx, conn, appCfg, target, out)
			if err != nil {
				return // the session ended first, as above
			}
			if !target.stopOnFailure && errors.Is(out.Err, errAppCrashed) && !followedExitStands(verdict != appOwn, last) {
				// A follow reports the end of an app it did not start neutrally
				// unless the recorded exit stands; Replaced() carries that.
				verdict = appWasReplaced
			}
			if verdict == appOwn && out.Err != nil && out.Observed && evidence.GetTerminationReason() != "" &&
				(evidence.GetExitCode() != out.Record.GetExitCode() || evidence.GetTerminationReason() != out.Record.GetTerminationReason()) {
				// The wait's poll caught the app before the agent recorded
				// its exit: report the exit recorded since.
				if fresh, crashed := projectready.CrashedOutcome(appCfg.AppID, evidence, 0, out.Readiness); crashed {
					out.Err = fresh.Err
				}
			}
		}
		if verdict == appExitUnreported && !target.stopOnFailure {
			verdict = appWasReplaced // a follow ends neutrally either way
		}
		switch verdict {
		case appWasReplaced:
			g.mu.Lock()
			g.replaced = true
			g.mu.Unlock()
			return
		case appExitUnreported:
			if out.Verdict != appExitUnreported { // gateAppReplaced's verdict, not the wait's
				readiness := out.Readiness
				if readiness == readinessPassed {
					readiness = readinessFailed
				}
				out = projectready.UnreportedExitOutcome(appCfg.AppID, readiness)
			}
		}
		reportWaitReadyOutcome(ctx, appCfg, out, false)
		if out.Err != nil {
			g.mu.Lock()
			g.err = out.Err
			g.mu.Unlock()
			switch {
			case !target.stopOnFailure:
			case verdict == appExitUnreported:
				cliLogln("Not stopping %s: the app on the device may be another deployment's.", containerDisplayName(appCfg))
			case stoppable:
				stopUnreadyApp(conn, appCfg)
			default:
				cliLogln("Not stopping %s: the device shows no task of it to stop.", containerDisplayName(appCfg))
			}
			return
		}
		onReady()
	}()
	return g
}

// gateAppReplaced reports whether a --wait-ready check that failed, or that
// passed after the run's own task ended, saw another deployment's doing: the
// app was replaced while the gate checked it (appWasReplaced), so the outcome
// is not this run's app's, and the app running now must not be stopped or get
// this run's hooks — nor may one the gate cannot tell from a replacement
// (appExitUnreported). ListContainers reports no container ID, so it judges
// the record behind a crash verdict or, otherwise, a fresh lookup
// (target.foreign first for the latter; the wait already applied it to the
// former), and confirms it with appReplaced — a clean exit too, since
// --wait-ready fails on one. stoppable says whether a failure may stop the
// app: not when the latest record judged shows no task of it (appStoppable);
// evidence and last are appReplaced's.
// An unreadable lookup keeps the outcome and today's stop. It returns ctx's
// error if ctx ends first.
func gateAppReplaced(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, target gateTarget, out waitReadyOutcome) (verdict appVerdict, stoppable bool, evidence, last *agentpb.AppContainer, err error) {
	c := out.Record
	if !out.Observed {
		taskEnded := target.ended() // sampled before the read, as in awaitAppReady
		lookupCtx, cancel := context.WithTimeout(ctx, projectready.StateTimeout)
		now, err := lookupAppContainer(lookupCtx, conn, appCfg.AppID)
		cancel()
		if ctx.Err() != nil {
			return appOwn, false, nil, nil, ctx.Err()
		}
		if err != nil {
			return appOwn, true, nil, nil, nil
		}
		if foreign := target.foreign(now, taskEnded); foreign != appOwn {
			return foreign, false, now, now, nil
		}
		c = now
	}
	verdict, evidence, last, err = appReplaced(ctx, conn, appCfg, target.base, c, target.ended)
	if err != nil {
		return appOwn, false, nil, nil, err
	}
	return verdict, appStoppable(evidence), evidence, last, nil
}

// ended reports whether the run's own output stream has ended.
func (target gateTarget) ended() bool {
	select {
	case <-target.taskEnded:
		return true
	default:
		return false // still open, or no such stream (nil)
	}
}

// foreign reports whether c is another deployment's app for certain
// (appWasReplaced): on another app_version than the baseline's, or running
// with a failure_count below the baseline's (a start reset it; the restart
// policy only raises it), or — when the run's own task had already exited
// (taskEnded) — at or below it: the run's task is gone, and a restart by the
// restart policy would have raised the count. That last sign counts only
// once a record the gate saw showed that the agent reports exits
// (appBaseline.seeing); until then it is appExitUnreported, since an agent
// that reports no restart count lists a restarted app that way too.
func (target gateTarget) foreign(c *agentpb.AppContainer, taskEnded bool) appVerdict {
	base := target.base.seeing(c)
	switch {
	case base.versionChanged(c):
		return appWasReplaced
	case c.GetRunningState() != agentpb.AppRunningState_RUNNING:
		return appOwn
	case c.GetFailureCount() < base.failures:
		return appWasReplaced
	case taskEnded && c.GetFailureCount() <= base.failures:
		return base.replacement()
	default:
		return appOwn
	}
}

// Err returns the gate's failure, or nil.
func (g *readinessGate) Err() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// Replaced reports whether the gate found that another deployment replaced
// the app while it checked it (for a follow, also that it cannot tell; see
// readinessGate).
func (g *readinessGate) Replaced() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.replaced
}

// wait blocks until the gate's goroutine has finished, so a caller can reap
// the hook runner it may have started.
func (g *readinessGate) wait() {
	if g != nil {
		<-g.done
	}
}

// finished is closed once the gate's goroutine has finished; for the nil gate
// it is nil, which never fires in a select.
func (g *readinessGate) finished() <-chan struct{} {
	if g == nil {
		return nil
	}
	return g.done
}

// stopUnreadyApp stops an attached run's app that failed --wait-ready, which
// also ends the run's output stream.
func stopUnreadyApp(conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig) {
	cliLogln("Stopping %s: it did not become ready.", containerDisplayName(appCfg))
	stopCtx, cancel := context.WithTimeout(context.Background(), attachedStopTimeout)
	defer cancel()
	if _, err := conn.ContainerService.StopContainer(stopCtx, &agentpb.StopContainerRequest{AppName: appCfg.ContainerName()}); err != nil {
		cliNotice("Could not stop %s: %v", containerDisplayName(appCfg), err)
	}
}

// hookRunnerOptions returns the options an attached run's serviceHookRunner
// gets: with --wait-ready the gate has already probed readiness by the time
// the runner starts, so the runner must not probe a second time.
func hookRunnerOptions(opts runOptions) runOptions {
	if opts.waitReady {
		opts.hostReadinessConfirmed = true
	}
	return opts
}
