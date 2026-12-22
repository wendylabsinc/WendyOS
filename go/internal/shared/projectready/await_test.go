package projectready

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func appSnapshot(name string, state agentpb.AppRunningState, exitCode int32, reason string, failures uint32) *agentpb.AppContainer {
	return &agentpb.AppContainer{AppName: name, RunningState: state, ExitCode: exitCode, TerminationReason: reason, FailureCount: failures}
}

// scriptedState returns a state func that walks snapshots (repeating the last)
// and an optional error script aligned with it.
func scriptedState(snapshots []*agentpb.AppContainer, errs ...error) func(context.Context) (*agentpb.AppContainer, error) {
	var mu sync.Mutex
	i := 0
	return func(context.Context) (*agentpb.AppContainer, error) {
		mu.Lock()
		defer mu.Unlock()
		n := min(i, len(snapshots)-1)
		var err error
		if i < len(errs) {
			err = errs[i]
		}
		i++
		return snapshots[n], err
	}
}

func bufferedTicks(n int) chan time.Time {
	c := make(chan time.Time, n)
	for range n {
		c <- time.Time{}
	}
	return c
}

func firedDeadline() chan time.Time {
	c := make(chan time.Time, 1)
	c <- time.Time{}
	return c
}

func runningSnapshot(failures uint32) *agentpb.AppContainer {
	return appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", failures)
}

func class(err error) string {
	switch {
	case errors.Is(err, ErrAppCrashed):
		return "app_crashed"
	case errors.Is(err, ErrReadinessTimeout):
		return "readiness_timeout"
	case err == nil:
		return ""
	default:
		return "unknown"
	}
}

func TestAwaitAppReady(t *testing.T) {
	probeOnCall := func(n int) func(context.Context) bool {
		calls := 0
		return func(context.Context) bool { calls++; return calls >= n }
	}
	// neverConfirmed's probe passes and fires its deadline, while every state
	// poll after the first fails.
	neverConfirmedDeadline := make(chan time.Time, 1)
	neverConfirmed := waitReadyChecks{
		tick:     bufferedTicks(1),
		deadline: neverConfirmedDeadline,
		limit:    30 * time.Second,
		probe: func(context.Context) bool {
			select {
			case neverConfirmedDeadline <- time.Time{}:
			default:
			}
			return true
		},
		state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)}, nil, errors.New("agent busy"), errors.New("agent busy"), errors.New("agent busy")),
	}
	for _, tc := range []struct {
		name          string
		checks        waitReadyChecks
		status        string
		readiness     string
		class         string
		exitCode      int32
		wantExitZero  bool // exitCode 0 means "not checked"; this requires a recorded 0
		wantInMessage string
	}{
		{
			name:      "probe passes on the second poll",
			checks:    waitReadyChecks{tick: bufferedTicks(3), probe: probeOnCall(2), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)})},
			status:    StatusReady,
			readiness: Passed,
		},
		{
			name:      "no probe: running when the window ends",
			checks:    waitReadyChecks{tick: make(chan time.Time), deadline: firedDeadline(), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)})},
			status:    StatusRunning,
			readiness: NotChecked,
		},
		{
			name:          "no probe: exits inside the window",
			checks:        waitReadyChecks{tick: bufferedTicks(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0)})},
			status:        StatusCrashed,
			readiness:     NotChecked,
			class:         "app_crashed",
			exitCode:      3,
			wantInMessage: "exit code 3",
		},
		{
			// --wait-ready promised a running app, so a clean exit fails too.
			name:          "no probe: exits cleanly inside the window",
			checks:        waitReadyChecks{tick: bufferedTicks(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)})},
			status:        StatusCrashed,
			readiness:     NotChecked,
			class:         "app_crashed",
			wantExitZero:  true,
			wantInMessage: "exited before becoming ready (exit code 0)",
		},
		{
			// Listed crash-looping, as after earlier restarts: still exit code 0.
			name:          "no probe: exits cleanly inside the window, listed crash-looping",
			checks:        waitReadyChecks{baseline: 2, tick: bufferedTicks(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(2), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "exited", 2)})},
			status:        StatusCrashed,
			readiness:     NotChecked,
			class:         "app_crashed",
			wantExitZero:  true,
			wantInMessage: "exited before becoming ready (exit code 0)",
		},
		{
			name:          "no probe: restarted by the restart policy inside the window",
			checks:        waitReadyChecks{baseline: 2, tick: bufferedTicks(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(2), runningSnapshot(3)})},
			status:        StatusCrashed,
			readiness:     NotChecked,
			class:         "app_crashed",
			wantInMessage: "restarted 1 time(s)",
		},
		{
			// The run started the app, so the count began at 0: a restart
			// before the first poll is still a restart (thombles, #2102).
			name:          "no probe: restarted before the first poll",
			checks:        waitReadyChecks{tick: make(chan time.Time), deadline: firedDeadline(), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(1)})},
			status:        StatusCrashed,
			readiness:     NotChecked,
			class:         "app_crashed",
			wantInMessage: "restarted 1 time(s)",
		},
		{
			name:          "probe: restarted before the first poll",
			checks:        waitReadyChecks{tick: bufferedTicks(1), probe: probeOnCall(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(1)})},
			status:        StatusCrashed,
			readiness:     Failed,
			class:         "app_crashed",
			wantInMessage: "restarted 1 time(s)",
		},
		{
			// A followed app's earlier restarts are not this run's to report.
			name:      "no probe: restarts before a followed app's baseline",
			checks:    waitReadyChecks{baseline: 2, tick: make(chan time.Time), deadline: firedDeadline(), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(2)})},
			status:    StatusRunning,
			readiness: NotChecked,
		},
		{
			name:          "probe never passes",
			checks:        waitReadyChecks{appID: "app", limit: 30 * time.Second, tick: make(chan time.Time), deadline: firedDeadline(), probe: func(context.Context) bool { return false }, state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)})},
			status:        StatusNotReady,
			readiness:     Failed,
			class:         "readiness_timeout",
			wantInMessage: "did not pass its readiness probe within 30s",
		},
		{
			name:      "transient state errors are tolerated",
			checks:    waitReadyChecks{tick: bufferedTicks(3), probe: probeOnCall(2), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)}, nil, errors.New("agent busy"))},
			status:    StatusReady,
			readiness: Passed,
		},
		{
			// An unread state does not confirm a passed probe; the next
			// tick's poll then shows the crash (thombles, #2102).
			name:      "probe passes but the confirmation poll fails",
			checks:    waitReadyChecks{tick: bufferedTicks(2), probe: probeOnCall(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0), runningSnapshot(0), runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0)}, nil, nil, errors.New("agent busy"))},
			status:    StatusCrashed,
			readiness: Failed,
			class:     "app_crashed",
			exitCode:  3,
		},
		{
			name:          "probe passes but the app's state is never confirmed",
			checks:        neverConfirmed,
			status:        StatusNotReady,
			readiness:     Failed,
			class:         "readiness_timeout",
			wantInMessage: "accepted connections within 30s, but its state could not be read to confirm it is still running: agent busy",
		},
		{
			name:      "probe passes but the app is gone by the confirmation poll",
			checks:    waitReadyChecks{tick: bufferedTicks(1), probe: probeOnCall(1), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0), runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1)})},
			status:    StatusCrashed,
			readiness: Failed,
			class:     "app_crashed",
			exitCode:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.checks.appID == "" {
				tc.checks.appID = "app"
			}
			out := awaitAppReady(context.Background(), tc.checks)
			if out.Status != tc.status || out.Readiness != tc.readiness {
				t.Fatalf("outcome = %+v, want status %q readiness %q", out, tc.status, tc.readiness)
			}
			if got := class(out.Err); got != tc.class {
				t.Fatalf("class = %q (err %v), want %q", got, out.Err, tc.class)
			}
			if tc.exitCode != 0 && (out.ExitCode == nil || *out.ExitCode != tc.exitCode) {
				t.Fatalf("exit code = %v, want %d", out.ExitCode, tc.exitCode)
			}
			if tc.wantExitZero && (out.ExitCode == nil || *out.ExitCode != 0) {
				t.Fatalf("exit code = %v, want a recorded 0", out.ExitCode)
			}
			if !strings.Contains(out.Message, tc.wantInMessage) {
				t.Fatalf("message %q does not contain %q", out.Message, tc.wantInMessage)
			}
		})
	}
}

func TestAwaitAppReadyInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := awaitAppReady(ctx, waitReadyChecks{appID: "app", tick: make(chan time.Time), state: scriptedState([]*agentpb.AppContainer{runningSnapshot(0)})})
	if out.Status != "" || !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("outcome = %+v, want an empty status and context.Canceled", out)
	}
}
