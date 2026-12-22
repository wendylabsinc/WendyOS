package projectready

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

const (
	// stabilityWindow is how long --wait-ready watches an app it
	// cannot probe from this machine (no readiness probe, or a cloud-tunnel
	// device with no active Wendy Mesh route whose LAN address does not answer
	// from here) before calling it running. 10 s is the agent restart
	// monitor's restartBackoffBase and two of its default 5 s ticks: an app
	// that dies at startup is by then either visibly not RUNNING (with the
	// exit the agent recorded) or already restarted, which raises its
	// failure_count.
	stabilityWindow = 10 * time.Second
	// StateTimeout bounds each ListContainers poll, including attached gate checks.
	StateTimeout = 3 * time.Second
)

// Status and readiness values are shared by JSON output and deployment receipts.
const (
	StatusReady    = "ready"     // probe passed (readiness "passed")
	StatusRunning  = "running"   // stayed up for the window (readiness "not_checked")
	StatusCrashed  = "crashed"   // exited (even with code 0) or restarted while waiting
	StatusNotReady = "not_ready" // probe deadline passed, or state unreadable
	StatusFailed   = "failed"    // the run failed before the wait (readiness "not_checked")

	Passed     = "passed"
	NotChecked = "not_checked"
	Failed     = "failed"
)

// Outcome describes a deployment readiness check. Err is non-nil on
// failure or cancellation. An interrupted wait carries no status.
type Outcome struct {
	Status            string `json:"status"`
	App               string `json:"app,omitempty"`
	Device            string `json:"device,omitempty"`
	Readiness         string `json:"readiness"`
	ExitCode          *int32 `json:"exit_code,omitempty"`
	TerminationReason string `json:"termination_reason,omitempty"`
	URL               string `json:"url,omitempty"`
	Message           string `json:"message,omitempty"`

	Err error `json:"-"`
	// Record and Observed retain the last state for attached replacement checks.
	Record   *agentpb.AppContainer `json:"-"`
	Observed bool                  `json:"-"`
	// Verdict distinguishes an ambiguous exit from a confirmed replacement.
	Verdict Verdict `json:"-"`
}

// waitReadyChecks are awaitAppReady's inputs, injectable so the probe and
// stability logic runs against scripted state and channels in tests.
type waitReadyChecks struct {
	appID    string
	limit    time.Duration // probe deadline, or the stability window (for messages)
	tick     <-chan time.Time
	deadline <-chan time.Time
	probe    func(context.Context) bool // nil: readiness is not checked from this machine
	state    func(context.Context) (*agentpb.AppContainer, error)
	// baseline is the app's restart count (failure_count) when the wait
	// began; a poll showing more means the restart policy restarted it. It
	// is known before the first poll, which may already show a restart: 0
	// for an app this run started, since the agent resets the count on
	// start, or the count the run saw when it chose to follow an app it
	// found running (WaitOptions.Baseline).
	baseline uint32
	// ended fires once an attached run's own output has ended — the task it
	// started exited — so the wait checks the app at once rather than probing
	// on; nil never fires.
	ended <-chan struct{}
	// foreign reports whether c, read by a state poll, is another
	// deployment's app (Replaced) or one the wait cannot tell from it
	// (ExitUnreported); taskEnded says ended had fired before that poll.
	// nil: never.
	foreign func(c *agentpb.AppContainer, taskEnded bool) Verdict
}

// awaitAppReady waits for a started app. With a probe it succeeds once the
// probe passes and the app is still running; without one it succeeds when the
// deadline (the stability window) finds the app still running and not
// restarted. It fails as soon as a poll shows the app exited, crash-looping,
// gone, or restarted (failure_count above c.baseline), or once ended fires
// and a poll finds the app running again. It ends without an outcome
// of its own (Replaced) as soon as a poll shows another deployment's
// app, and as not_ready (UnreportedExitOutcome) when a poll shows one it
// cannot tell from that. Transient ListContainers errors are tolerated until
// the deadline, but a passed probe counts only once a poll right after it
// confirms the app is still running.
func awaitAppReady(ctx context.Context, c waitReadyChecks) Outcome {
	checked := c.probe != nil
	onFailure := NotChecked
	if checked {
		onFailure = Failed
	}
	// poll reads the app's state and whether it is another deployment's app.
	// It samples ended before the read: a record read before this run's
	// output ended may be of the run's own task, still running.
	poll := func() (container *agentpb.AppContainer, foreign Verdict, err error) {
		taskEnded := false
		select {
		case <-c.ended:
			taskEnded = true
		default:
		}
		container, err = c.state(ctx)
		if err != nil || c.foreign == nil {
			return container, Own, err
		}
		return container, c.foreign(container, taskEnded), nil
	}
	interrupted := func() Outcome { return Outcome{Err: ctx.Err()} }
	// foreignOutcome ends the wait on a poll's verdict other than Own.
	foreignOutcome := func(foreign Verdict) Outcome {
		if foreign == ExitUnreported {
			return UnreportedExitOutcome(c.appID, onFailure)
		}
		return Outcome{Verdict: Replaced}
	}
	if ctx.Err() != nil {
		return interrupted()
	}
	_, foreign, _ := poll()
	switch {
	case ctx.Err() != nil:
		return interrupted()
	case foreign != Own:
		return foreignOutcome(foreign)
	}
	// unconfirmed is the error of the latest poll that failed to confirm a
	// passed probe; nil once one succeeds.
	var unconfirmed error
	ended := c.ended
	for {
		taskEnded := false
		select {
		case <-ctx.Done():
			return interrupted()
		case <-c.deadline:
			if checked && unconfirmed != nil {
				return notReadyOutcome(Failed, "app %s accepted connections within %s, but its state could not be read to confirm it is still running: %v", c.appID, c.limit, unconfirmed)
			}
			if checked {
				return notReadyOutcome(Failed, "app %s did not pass its readiness probe within %s", c.appID, c.limit)
			}
			container, foreign, err := poll()
			switch {
			case ctx.Err() != nil:
				return interrupted()
			case foreign != Own:
				return foreignOutcome(foreign)
			case err != nil:
				return notReadyOutcome(NotChecked, "could not confirm app %s is still running: %v", c.appID, err)
			}
			if out, crashed := CrashedOutcome(c.appID, container, c.baseline, onFailure); crashed {
				return out
			}
			return Outcome{Status: StatusRunning, Readiness: NotChecked}
		case <-ended:
			ended, taskEnded = nil, true
		case <-c.tick:
		}
		container, foreign, err := poll()
		switch {
		case ctx.Err() != nil:
			return interrupted()
		case foreign != Own:
			return foreignOutcome(foreign)
		}
		if err == nil {
			if out, crashed := CrashedOutcome(c.appID, container, c.baseline, onFailure); crashed {
				return out
			}
			if taskEnded {
				// The run's task exited before the app became ready, and the
				// app runs again with no start resetting its count.
				err := failuref(ErrAppCrashed, "app %s exited before becoming ready and was restarted by its restart policy; see its logs with `wendy device logs --app %s`", c.appID, c.appID)
				return Outcome{Status: StatusCrashed, Readiness: onFailure, Message: err.Error(), Err: err, Record: container, Observed: true}
			}
		}
		if checked && c.probe(ctx) {
			if ctx.Err() != nil {
				return interrupted()
			}
			// The port answered; make sure it is still this run's process.
			// Without a state to judge, the probe proves nothing yet: probe
			// and confirm again on the next tick, until the deadline.
			container, foreign, err := poll()
			switch {
			case ctx.Err() != nil:
				return interrupted()
			case foreign != Own:
				return foreignOutcome(foreign)
			case err != nil:
				unconfirmed = err
				continue
			}
			if out, crashed := CrashedOutcome(c.appID, container, c.baseline, onFailure); crashed {
				return out
			}
			return Outcome{Status: StatusReady, Readiness: Passed}
		}
	}
}

func notReadyOutcome(readiness, format string, args ...any) Outcome {
	err := failuref(ErrReadinessTimeout, format, args...)
	return Outcome{Status: StatusNotReady, Readiness: readiness, Message: err.Error(), Err: err}
}

// UnreportedExitOutcome is --wait-ready's outcome for an app it cannot tell
// from another deployment's because the device did not report how the app
// exited (ExitUnreported): not_ready, since the run can prove neither a
// crash nor a replacement, and never a reason to stop the app.
func UnreportedExitOutcome(appID, readiness string) Outcome {
	out := notReadyOutcome(readiness, "could not confirm app %s became ready: it stopped, and the device did not report how it exited, so it may have crashed and been restarted by its restart policy, or another deployment may have replaced it; see its logs with `wendy device logs --app %s`", appID, appID)
	out.Verdict = ExitUnreported
	return out
}

// CrashedOutcome reports whether c shows appID failing while --wait-ready
// watched it, and the outcome if so. Unlike appExitFailure, any stop counts —
// a clean exit included — because the run promised a running app.
func CrashedOutcome(appID string, c *agentpb.AppContainer, baseline uint32, readiness string) (Outcome, bool) {
	var err error
	switch {
	case c == nil:
		err = failuref(ErrAppCrashed, "app %s is no longer reported by the device", appID)
	case c.GetRunningState() != agentpb.AppRunningState_RUNNING && c.GetTerminationReason() == "exited":
		// "exited" is the agent's word for exit code 0.
		err = failuref(ErrAppCrashed, "app %s exited before becoming ready (exit code 0); see its logs with `wendy device logs --app %s`", appID, appID)
	case c.GetRunningState() != agentpb.AppRunningState_RUNNING:
		err = CrashError(appID, c)
	case c.GetFailureCount() > baseline:
		err = failuref(ErrAppCrashed, "app %s exited and was restarted %d time(s) by its restart policy while starting; see its logs with `wendy device logs --app %s`", appID, c.GetFailureCount()-baseline, appID)
	default:
		return Outcome{}, false
	}
	out := Outcome{Status: StatusCrashed, Readiness: readiness, Message: err.Error(), Err: err, Record: c, Observed: true}
	if c != nil && c.GetTerminationReason() != "" {
		code := c.GetExitCode()
		out.ExitCode, out.TerminationReason = &code, c.GetTerminationReason()
	}
	return out, true
}

// Receipt retains crash diagnostics and a recorded exit code, including zero.
func (out Outcome) Receipt() deploy.Receipt {
	return deploy.Receipt{Status: out.Status, App: out.App, Readiness: out.Readiness, URL: out.URL, ExitCode: out.ExitCode, TerminationReason: out.TerminationReason, Message: out.Message}
}
