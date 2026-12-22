package commands

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// scriptedContainerClient is a WendyContainerServiceClient whose
// ListContainers walks a script of snapshots (repeating the last one), whose
// StartContainer hands out a canned stream (AttachContainer reports an old
// agent, so the registry path falls back to it), and whose StopContainer
// records what it was asked to stop. That is enough to drive every attached
// and detached run path against a device whose app state changes over time.
type scriptedContainerClient struct {
	agentpb.WendyContainerServiceClient // embedded nil — satisfies the interface

	mu          sync.Mutex
	snapshots   []*agentpb.AppContainer
	listErr     error
	listCalls   int
	stream      grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
	stopped     []string
	stopCtxErrs []error
	stopErr     error
	onStop      func()
	onList      func(call int) // after the call-th ListContainers (1-based) is served
}

func (c *scriptedContainerClient) ListContainers(context.Context, *agentpb.ListContainersRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.ListContainersResponse], error) {
	c.mu.Lock()
	if c.listErr != nil {
		c.mu.Unlock()
		return nil, c.listErr
	}
	var snap *agentpb.AppContainer
	if n := len(c.snapshots); n > 0 {
		snap = c.snapshots[min(c.listCalls, n-1)]
	}
	c.listCalls++
	call, onList := c.listCalls, c.onList
	c.mu.Unlock()
	if onList != nil {
		onList(call)
	}
	return &fakeListContainersStream{resp: &agentpb.ListContainersResponse{Container: snap}}, nil
}

func (c *scriptedContainerClient) lists() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listCalls
}

func (c *scriptedContainerClient) AttachContainer(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[agentpb.AttachContainerRequest, agentpb.RunContainerLayersResponse], error) {
	return nil, status.Error(codes.Unimplemented, "scripted agent predates AttachContainer")
}

func (c *scriptedContainerClient) StartContainer(context.Context, *agentpb.StartContainerRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse], error) {
	return c.stream, nil
}

func (c *scriptedContainerClient) StopContainer(ctx context.Context, req *agentpb.StopContainerRequest, _ ...grpc.CallOption) (*agentpb.StopContainerResponse, error) {
	c.mu.Lock()
	c.stopped = append(c.stopped, req.GetAppName())
	c.stopCtxErrs = append(c.stopCtxErrs, ctx.Err())
	onStop := c.onStop
	c.mu.Unlock()
	if onStop != nil {
		onStop()
	}
	return &agentpb.StopContainerResponse{}, c.stopErr
}

func (c *scriptedContainerClient) stops() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.stopped...)
}

func appSnapshot(name string, state agentpb.AppRunningState, exitCode int32, reason string, failures uint32) *agentpb.AppContainer {
	return &agentpb.AppContainer{AppName: name, RunningState: state, ExitCode: exitCode, TerminationReason: reason, FailureCount: failures}
}

func TestAppExitFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		c     *agentpb.AppContainer
		crash bool
		want  []string
	}{
		{name: "not reported", c: nil},
		{name: "running", c: appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0)},
		{name: "old agent records no exit", c: appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "", 0)},
		{name: "clean exit", c: appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)},
		// failure_count counts restarts until the app's next start, so an app
		// restarted before is listed crash-looping after a clean exit too.
		{name: "clean exit while crash-looping", c: appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "exited", 2)},
		{name: "crash", c: appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), crash: true,
			want: []string{"app app stopped unexpectedly", "exit code 3", `termination reason "crashed"`, "wendy device logs --app app"}},
		{name: "oom", c: appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "oom_killed", 0), crash: true,
			want: []string{"exit code 137", `"oom_killed"`}},
		{name: "never started", c: appSnapshot("app", agentpb.AppRunningState_STOPPED, -1, "start_failed", 0), crash: true,
			want: []string{"exit code -1", `"start_failed"`}},
		{name: "crash loop", c: appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 2, "crashed", 4), crash: true,
			want: []string{"app app is crash-looping", "exit code 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := appExitFailure("app", tc.c)
			if !tc.crash {
				if err != nil {
					t.Fatalf("appExitFailure = %v, want nil", err)
				}
				return
			}
			if got := ErrorClass(err); got != "app_crashed" {
				t.Fatalf("class = %q (err %v), want app_crashed", got, err)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q is missing %q", err, want)
				}
			}
		})
	}
}

func TestStreamRunContainer_AttachedCrashExitsNonZero(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow) // a crash is confirmed before it is reported
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{appSnapshot("crash-app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0)}}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
	err := streamRunContainerWithStarted(context.Background(), conn, &deploymentAckStream{remaining: 1, err: io.EOF}, &appconfig.AppConfig{AppID: "crash-app"}, runOptions{}, nil)
	if got := ErrorClass(err); got != "app_crashed" {
		t.Fatalf("class = %q (err %v), want app_crashed", got, err)
	}
	if !strings.Contains(err.Error(), "exit code 3") {
		t.Fatalf("error %q does not name the exit code", err)
	}
}

func TestStreamRunContainer_AttachedCleanExitStaysSuccessful(t *testing.T) {
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{appSnapshot("done-app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)}}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
	out := captureStderr(t, func() {
		if err := streamRunContainerWithStarted(context.Background(), conn, &deploymentAckStream{remaining: 1, err: io.EOF}, &appconfig.AppConfig{AppID: "done-app"}, runOptions{}, nil); err != nil {
			t.Fatalf("clean exit returned %v", err)
		}
	})
	if !strings.Contains(out, "stopped") {
		t.Fatalf("missing the stopped line: %q", out)
	}
}

// failure_count counts every restart by the restart policy until the app's
// next start, so once its restart policy has restarted an app, a clean exit
// (code 0) under a policy that restarts it again is listed crash-looping with
// the reason "exited" until that restart. It is still a clean exit: reported
// at once as a stop, with no confirmation window, on every path that runs
// without --wait-ready.
func TestCleanExitWhileCrashLoopingIsAStop(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	cleanLoop := appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "exited", 2)
	for _, path := range []string{"attached", "follow"} {
		t.Run(path, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{cleanLoop}}
			wantLists := 1
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, TelemetryService: followTelemetry()}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			out := captureStderr(t, func() {
				if path == "attached" {
					err = streamRunContainerWithStarted(ctx, conn, &deploymentAckStream{remaining: 1, err: io.EOF}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, nil)
				} else {
					// The reviewer's repro: the follow saw the app running with
					// its earlier restarts counted, then the clean exit.
					fake.snapshots = replaceSequence(runningSnapshot(2), cleanLoop)
					wantLists = 2
					err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{failures: 2})
				}
			})
			if err != nil {
				t.Fatalf("err = %v (class %q), want nil: exit code 0 is a clean exit", err, ErrorClass(err))
			}
			if strings.Count(out, "Application app") != 1 || !strings.Contains(out, "Application app stopped.") {
				t.Fatalf("output %q, want exactly the stopped line", out)
			}
			if got := fake.lists(); got != wantLists {
				t.Fatalf("ListContainers calls = %d, want %d: a clean exit is reported at once", got, wantLists)
			}
		})
	}
}

// checkingLine is the status line a run prints as its confirmation window
// starts (appReplaced).
const checkingLine = "Checking how app exited..."

// The up to 3 s confirmation starts with one status line, so a terminal is
// not left with a silent pause (and a Ctrl-C there is no surprise); a verdict
// made at once prints none. The line goes to stderr: stdout stays empty, in
// JSON mode too.
func TestConfirmationWindowAnnouncesItself(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	previous := jsonOutput
	t.Cleanup(func() { jsonOutput = previous })
	jsonOutput = true
	crash := appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0)
	for _, tc := range []struct {
		name      string
		path      string
		cfg       *appconfig.AppConfig
		snapshots []*agentpb.AppContainer
		lines     int
	}{
		{name: "a crash confirmed over the whole window", path: "attached", snapshots: replaceSequence(crash), lines: 1},
		{name: "a replacement found during the window", path: "attached", snapshots: replaceSequence(killRecord(), runningSnapshot(0)), lines: 1},
		{name: "a crash confirmed while following", path: "follow", snapshots: replaceSequence(runningSnapshot(0), crash), lines: 1},
		{name: "a crash confirmed by the --wait-ready check", path: "wait-ready", snapshots: replaceSequence(runningSnapshot(0), crash), lines: 1},
		{name: "a clean exit, at once", path: "attached", snapshots: replaceSequence(appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0))},
		{name: "running with no restart counted, at once", path: "attached", snapshots: replaceSequence(runningSnapshot(0))},
		{name: "another version, at once", path: "attached", cfg: &appconfig.AppConfig{AppID: "app", Version: "1.0"}, snapshots: replaceSequence(withAppVersion(crash, "2.0"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			if cfg == nil {
				cfg = &appconfig.AppConfig{AppID: "app"}
			}
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, TelemetryService: followTelemetry()}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var stderr string
			stdout := captureStdout(t, func() {
				stderr = captureStderr(t, func() {
					switch tc.path {
					case "attached":
						_ = attachedExitOutcome(ctx, conn, cfg)
					case "follow":
						_ = followExistingContainer(ctx, conn, cfg, runOptions{}, appBaseline{})
					case "wait-ready":
						conn.ContainerService = exitAfterBaselinePoll(fake, nil)
						_ = streamRunContainerWithStarted(ctx, conn, fake.stream, cfg, runOptions{waitReady: true, readinessTimeout: 10 * time.Second}, nil)
					}
				})
			})
			if got := strings.Count(stderr, checkingLine); got != tc.lines {
				t.Fatalf("%q printed %d times, want %d:\n%s", checkingLine, got, tc.lines, stderr)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

// A crash-looping app the monitor restarted before the post-EOF lookup reads
// as RUNNING with its exit labels hidden: the CLI cannot prove a crash, so it
// says so and keeps the historical success rather than guessing.
func TestAttachedExitOutcome_RestartedBeforeLookupIsNotAFailure(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow) // the raised count must last the window
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{appSnapshot("loop-app", agentpb.AppRunningState_RUNNING, 0, "", 1)}}
	conn := &grpcclient.AgentConnection{ContainerService: fake}
	start := time.Now()
	out := captureStderr(t, func() {
		if err := attachedExitOutcome(context.Background(), conn, &appconfig.AppConfig{AppID: "loop-app"}); err != nil {
			t.Fatalf("attachedExitOutcome = %v, want nil", err)
		}
	})
	if !strings.Contains(out, "restarted by its restart policy") {
		t.Fatalf("missing restart notice: %q", out)
	}
	if took := time.Since(start); took < sigkillTestWindow {
		t.Fatalf("printed the restart notice after %s, before the %s window confirmed it", took, sigkillTestWindow)
	}
}

// The two replace sequences measured on a device, polled every ~70 ms while
// another deployment replaced an app — [state, failure_count, exit] — as
// attachedExitOutcome finds them when its output ends:
//
//	1: running → crash-looping with its stale exit (the kill counted) → running
//	2: running → not listed → running with the kill counted → stopped with
//	   the kill's late exit 137 (count 0) → running (count 0)
//
// The restart monitor counts the kill, so the new app is briefly listed
// running with a raised count before its start resets it: neither the stale
// exit nor that raised count may end the run as a crash, or as "restarted by
// its restart policy".
func TestAttachedExitOutcome_MeasuredReplaceSequences(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range []struct {
		name       string
		snapshots  []*agentpb.AppContainer
		wantNotice string
		minTime    time.Duration
	}{
		{name: "measured 1: stale exit, then the raised count, then reset", wantNotice: "replaced by another deployment", snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), runningSnapshot(1), runningSnapshot(0))},
		{name: "measured 2: not listed, then the raised count", wantNotice: "replaced by another deployment", snapshots: replaceSequence(
			notListed, runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		{name: "measured 2: the raised count, then the late SIGKILL exit", wantNotice: "replaced by another deployment", snapshots: replaceSequence(
			runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		{name: "a genuine restart keeps its count for the window", wantNotice: "restarted by its restart policy", minTime: sigkillTestWindow, snapshots: replaceSequence(
			runningSnapshot(1))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			conn := &grpcclient.AgentConnection{ContainerService: fake}
			var err error
			start := time.Now()
			out := captureStderr(t, func() {
				err = attachedExitOutcome(context.Background(), conn, &appconfig.AppConfig{AppID: "app"})
			})
			took := time.Since(start)
			if err != nil {
				t.Fatalf("attachedExitOutcome = %v, want nil", err)
			}
			if !strings.Contains(out, tc.wantNotice) || strings.Count(out, "Application app") != 1 {
				t.Fatalf("output %q, want exactly one notice containing %q", out, tc.wantNotice)
			}
			if took < tc.minTime {
				t.Fatalf("decided after %s, before the %s window ended", took, tc.minTime)
			}
		})
	}
}

func TestAttachedExitOutcome_UnreadableStatusKeepsSuccess(t *testing.T) {
	fake := &scriptedContainerClient{listErr: errors.New("agent busy")}
	conn := &grpcclient.AgentConnection{ContainerService: fake}
	if err := attachedExitOutcome(context.Background(), conn, &appconfig.AppConfig{AppID: "app"}); err != nil {
		t.Fatalf("attachedExitOutcome = %v, want nil", err)
	}
}

func TestStartExistingContainer_AttachedCrashExitsNonZero(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow) // a crash is confirmed before it is reported
	fake := &scriptedContainerClient{
		snapshots: []*agentpb.AppContainer{appSnapshot("crash-app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0)},
		stream:    &deploymentAckStream{remaining: 1, err: io.EOF},
	}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
	err := startExistingContainer(context.Background(), conn, &appconfig.AppConfig{AppID: "crash-app"}, runOptions{})
	if got := ErrorClass(err); got != "app_crashed" {
		t.Fatalf("class = %q (err %v), want app_crashed", got, err)
	}
}

func TestFollowExistingContainer_CrashLoopExitsNonZero(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow) // a crash is confirmed before it is reported
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 2, "crashed", 1),
	}}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := followExistingContainer(ctx, &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
	if got := ErrorClass(err); got != "app_crashed" {
		t.Fatalf("class = %q (err %v), want app_crashed", got, err)
	}
}

// shortenReplaceConfirm shrinks the window a run spends confirming a SIGKILL
// exit, and the follow loop's poll, so the tests that wait them out stay fast.
func shortenReplaceConfirm(t *testing.T, window time.Duration) {
	t.Helper()
	origWindow, origPoll, origFollow := appReplaceConfirmWindow, appReplaceConfirmPoll, followStatePoll
	appReplaceConfirmWindow, appReplaceConfirmPoll, followStatePoll = window, 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		appReplaceConfirmWindow, appReplaceConfirmPoll, followStatePoll = origWindow, origPoll, origFollow
	})
}

const sigkillTestWindow = 200 * time.Millisecond

// sigkillExitCases script what the agent reports after an attached or
// followed app stopped. The agent's replace path SIGKILLs the old task, which
// it records as exit code 137 / "crashed" — the same record a genuine SIGKILL
// leaves — so a 137 record is re-checked for a short window: a fresh app
// (running with failure_count 0, created but not started, or gone) means
// another deployment replaced it; a restart by the restart policy or the same
// record for the whole window means it crashed. Any other exit is decided at
// once, with no further ListContainers call.
var sigkillExitCases = []struct {
	name      string
	snapshots []*agentpb.AppContainer
	crash     string        // the error's expected exit detail; "" means the run succeeds
	lists     int           // exact ListContainers calls, 0 = more than two
	minTime   time.Duration // the least the decision may take
}{
	{name: "replaced by a running app", lists: 2, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
	}},
	{name: "replaced and no longer reported", lists: 2, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
		nil,
	}},
	{name: "replaced by an app not started yet", lists: 3, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "", 0),
	}},
	{name: "SIGKILL record stays for the window", crash: "exit code 137", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
	}},
	// While the agent replaces the app it can list the killed task as
	// crash-looping: its restart decision ignores the replace in progress.
	{name: "replaced while the killed task is listed as crash-looping", lists: 2, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 1),
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
	}},
	{name: "crash-looping SIGKILL record stays for the window", crash: "exit code 137", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 1),
	}},
	// The rest of the agent's replace: it deletes the killed task's
	// container (the SIGKILL record may never be listed: recording it races
	// the delete), prepares the new image while the app is not listed, and
	// creates the new container — stopped with no exit recorded, or
	// crash-looping while the old registration's count is above 0 — which it
	// starts afterwards.
	{name: "the whole replace sequence", lists: 2, snapshots: replaceSequence(killRecord(), notListed, notListed, createdStopped(), runningSnapshot(0))},
	{name: "no SIGKILL record: not listed, then running", lists: 3, snapshots: replaceSequence(notListed, notListed, runningSnapshot(0))},
	{name: "no SIGKILL record: not listed, then created", lists: 2, snapshots: replaceSequence(notListed, createdStopped(), runningSnapshot(0))},
	{name: "created, not started, listed as crash-looping, then running", lists: 2, snapshots: replaceSequence(createdLooping(), runningSnapshot(0))},
	// Agents with exit reporting record every crash's exit: only a
	// replacement's container that has not started is listed like this.
	{name: "crash-looping with no exit recorded for the window", minTime: sigkillTestWindow, snapshots: replaceSequence(createdLooping())},
	{name: "a crash recorded after a stop with no exit is judged by that crash", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(createdStopped(),
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 1))},
	// A restart by the restart policy (a raised count) is the app's own only
	// if it lasts the window: during a replace the agent briefly lists the
	// new app with the kill counted.
	{name: "restarted by the restart policy", crash: "exit code 137", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0),
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 1),
	}},
	// Every recorded exit is confirmed before it is reported: the agent
	// never clears an exit it recorded, so the killed app of a replace can be
	// listed with an exit it recorded earlier (a stale one, from a crash its
	// restart policy recovered from) when the kill's own exit loses the race
	// with the delete.
	{name: "a recorded crash stays for the window", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
	{name: "a recorded crash, then a fresh app running", lists: 2, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), runningSnapshot(0))},
	{name: "a crash, then restarted by the restart policy", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 0), runningSnapshot(1))},
	{name: "an OOM kill stays for the window", crash: `"oom_killed"`, minTime: sigkillTestWindow, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "oom_killed", 0))},
	{name: "an OOM kill, then a fresh app running", lists: 2, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "oom_killed", 0), runningSnapshot(0))},
	{name: "a stale recorded crash, then the rest of the replace", lists: 2, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 0), notListed, createdStopped(), runningSnapshot(0))},
	{name: "a stale recorded crash, then the new container created", lists: 2, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 0), createdStopped(), runningSnapshot(0))},
	{name: "a stale crash-loop record, then the new app running", lists: 2, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 0), runningSnapshot(0))},
	// The agent lists a task stopped before it records the task's exit, so a
	// poll can catch the previous exit first: the one recorded next is this
	// exit, and the one reported.
	{name: "a stale exit, then the fresh one recorded", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
	{name: "no exit yet, then the fresh one recorded", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(
		createdStopped(), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
}

// followedNotice is how a run that only follows an app reports its end when
// the recorded exit does not stand (noteFollowedAppEnded).
const followedNotice = "Application app stopped; it may have been replaced by another deployment or restarted by its restart policy."

// followedCrash is the crash a follow reports for a case scripted to end on
// last: only a crash whose app is still stopped with an exit recorded at the
// end of the window; "" (the neutral notice) otherwise — a replacement, or
// the app running again.
func followedCrash(crash string, snapshots []*agentpb.AppContainer) string {
	last := snapshots[len(snapshots)-1]
	if crash != "" && last != nil && last.GetRunningState() != agentpb.AppRunningState_RUNNING && last.GetTerminationReason() != "" {
		return crash
	}
	return ""
}

// checkSIGKILLExit checks how a run ended: crash names the exit it must
// report, or "" for no crash — the replaced notice, or for a follow
// (followed) the neutral one.
func checkSIGKILLExit(t *testing.T, fake *scriptedContainerClient, followed bool, crash string, lists int, minTime, took time.Duration, out string, err error) {
	t.Helper()
	if crash == "" {
		if err != nil {
			t.Fatalf("returned %v, want nil", err)
		}
		notice := "Application app was replaced by another deployment."
		if followed {
			notice = followedNotice
		}
		if strings.Count(out, notice) != 1 || (followed && strings.Contains(out, "was replaced by another deployment.")) {
			t.Errorf("want exactly the notice %q: %q", notice, out)
		}
		if strings.Contains(out, "stopped.") {
			t.Errorf("a replaced app also reported as stopped: %q", out)
		}
	} else {
		if got := ErrorClass(err); got != "app_crashed" {
			t.Fatalf("class = %q (err %v), want app_crashed", got, err)
		}
		if !strings.Contains(err.Error(), crash) {
			t.Errorf("error %q does not name %s", err, crash)
		}
		if strings.Contains(out, "replaced") {
			t.Errorf("a crash reported as a replacement: %q", out)
		}
	}
	switch got := fake.lists(); {
	case lists == 0 && got <= 2:
		t.Errorf("ListContainers calls = %d, want the window's repeated polls", got)
	case lists != 0 && got != lists:
		t.Errorf("ListContainers calls = %d, want %d", got, lists)
	}
	if took < minTime {
		t.Errorf("decided after %s, before the %s window ended", took, minTime)
	}
	if stops := fake.stops(); len(stops) != 0 {
		t.Errorf("stopped %v; the run's app had already exited", stops)
	}
}

func TestAttachedExitOutcome_ConfirmsSIGKILLBeforeReportingACrash(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range sigkillExitCases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			conn := &grpcclient.AgentConnection{ContainerService: fake}
			var err error
			start := time.Now()
			out := captureStderr(t, func() {
				err = attachedExitOutcome(context.Background(), conn, &appconfig.AppConfig{AppID: "app"})
			})
			checkSIGKILLExit(t, fake, false, tc.crash, tc.lists, tc.minTime, time.Since(start), out, err)
		})
	}
}

// The attached chunk-diff path reaches attachedExitOutcome when the agent
// closes the output stream — which it does when another deployment kills the
// task to replace it.
func TestStreamRunContainer_AppReplacedByAnotherDeployIsNotACrash(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	fake := &scriptedContainerClient{snapshots: sigkillExitCases[0].snapshots}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
	out := captureStderr(t, func() {
		if err := streamRunContainerWithStarted(context.Background(), conn, &deploymentAckStream{remaining: 1, err: io.EOF}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, nil); err != nil {
			t.Fatalf("replaced app returned %v, want nil", err)
		}
	})
	if !strings.Contains(out, "replaced by another deployment") {
		t.Fatalf("missing the replaced notice: %q", out)
	}
}

func TestFollowExistingContainer_ConfirmsSIGKILLBeforeReportingACrash(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range sigkillExitCases {
		t.Run(tc.name, func(t *testing.T) {
			// The follow loop's first state poll comes one followStatePoll
			// in, so time the decision from that poll rather than from the
			// call.
			var firstPoll time.Time
			fake := &scriptedContainerClient{snapshots: tc.snapshots, onList: func(call int) {
				if call == 1 {
					firstPoll = time.Now()
				}
			}}
			telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
			conn := &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			var took time.Duration
			out := captureStderr(t, func() {
				err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
				took = time.Since(firstPoll)
			})
			checkSIGKILLExit(t, fake, true, followedCrash(tc.crash, tc.snapshots), tc.lists, tc.minTime, took, out, err)
		})
	}
}

// A followed app may have been restarted before the follow began (after a
// device reboot, say), so its failure_count starts above 0. Each restart by
// the restart policy raises the count and a replacement's start resets it, so
// a SIGKILL record is judged against the count the follow started from, and a
// different app_version is another deployment's outright.
func TestFollowExistingContainer_JudgesAgainstTheFollowedBaseline(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	base := appBaseline{failures: 2, version: "1.0"}
	withVersion := func(c *agentpb.AppContainer, version string) *agentpb.AppContainer {
		c.AppVersion = version
		return c
	}
	for _, tc := range []struct {
		name      string
		snapshots []*agentpb.AppContainer
		crash     string
		lists     int
		minTime   time.Duration
	}{
		{name: "replaced while the killed task is listed as crash-looping", lists: 2, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 3),
			appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
		}},
		{name: "replaced after a SIGKILL stop", lists: 2, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 2),
			appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
		}},
		{name: "replaced by an app its restart policy already restarted", lists: 2, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 2),
			appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 1),
		}},
		{name: "replaced by another version", lists: 2, snapshots: []*agentpb.AppContainer{
			withVersion(appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 2), "1.0"),
			withVersion(appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 5), "2.0"),
		}},
		{name: "another version's crash is not this app's", lists: 1, snapshots: []*agentpb.AppContainer{
			withVersion(appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), "2.0"),
		}},
		{name: "restarted by the restart policy", crash: "exit code 137", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 2),
			appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 3),
		}},
		{name: "crash-looping SIGKILL record stays for the window", crash: "exit code 137", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 3),
		}},
		{name: "a recorded crash loop, then a fresh app running", lists: 2, snapshots: []*agentpb.AppContainer{
			withVersion(appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 2, "crashed", 3), "1.0"),
			appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 0),
		}},
		{name: "a recorded crash loop stays for the window", crash: "exit code 2", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
			withVersion(appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 2, "crashed", 3), "1.0"),
		}},
		{name: "a crash loop restarted again by the restart policy", crash: "exit code 2", minTime: sigkillTestWindow, snapshots: []*agentpb.AppContainer{
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 2, "crashed", 3), runningSnapshot(4),
		}},
		// A stale exit (from a crash before the follow began) on the killed
		// app of a replace, the recorded count carried over.
		{name: "a stale recorded crash, then the rest of the replace", lists: 2, snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 2), notListed,
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 2), runningSnapshot(0))},
		// A count below the previous record's: a start reset it.
		{name: "a stale recorded crash, then another exit with the count reset", lists: 2, snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 2), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
		{name: "a stale recorded crash, then the fresh one with the same count", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 2), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 2))},
		// The new container, created but not started, is listed with the old
		// registration's count, as crash-looping, and no exit recorded.
		{name: "created with the old count, then running", lists: 2, snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 2), runningSnapshot(0))},
		{name: "the whole replace sequence", lists: 2, snapshots: replaceSequence(
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 2), notListed, notListed,
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 2), runningSnapshot(0))},
		{name: "not listed, then created with the old count", lists: 2, snapshots: replaceSequence(
			notListed, appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 2), runningSnapshot(0))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var firstPoll time.Time
			fake := &scriptedContainerClient{snapshots: tc.snapshots, onList: func(call int) {
				if call == 1 {
					firstPoll = time.Now()
				}
			}}
			telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
			conn := &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			var took time.Duration
			out := captureStderr(t, func() {
				err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, base)
				took = time.Since(firstPoll)
			})
			checkSIGKILLExit(t, fake, true, followedCrash(tc.crash, tc.snapshots), tc.lists, tc.minTime, took, out, err)
		})
	}
}

// When the window ends on a record that is still uncertain, the verdict
// depends on what the run knows: an app not listed at all is a replacement
// for a run whose own task ended (nothing of it is listed; the new image is
// still being prepared), while a follow, which started no task, reports that
// end neutrally. An app stopped with no exit recorded is a stop for both — on
// agents with exit reporting that is how a stop by the user is listed.
func TestUncertainRecordForTheWholeWindow(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range []struct {
		name, path string
		record     *agentpb.AppContainer
		want       string
	}{
		{name: "not listed", path: "attached", record: notListed, want: "Application app was replaced by another deployment."},
		{name: "not listed", path: "follow", record: notListed, want: followedNotice},
		{name: "stopped, no exit recorded", path: "attached", record: createdStopped(), want: "Application app stopped."},
		{name: "stopped, no exit recorded", path: "follow", record: createdStopped(), want: "Application app stopped."},
	} {
		t.Run(tc.name+"/"+tc.path, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{tc.record}}
			conn := &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			out := captureStderr(t, func() {
				if tc.path == "attached" {
					err = attachedExitOutcome(ctx, conn, &appconfig.AppConfig{AppID: "app"})
				} else {
					err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
				}
			})
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if fake.lists() <= 2 {
				t.Errorf("ListContainers calls = %d, want the window's repeated polls", fake.lists())
			}
			if strings.Count(out, "Application app") != 1 || !strings.Contains(out, tc.want) {
				t.Fatalf("output %q, want exactly %q", out, tc.want)
			}
		})
	}
}

// unreportedNotice is how a run that started the app reports its end when
// the device did not report how it exited (noteExitUnreported).
const unreportedNotice = "Application app stopped; the device did not report how it exited, so it may have crashed and been restarted by its restart policy, or another deployment may have replaced it."

// Go agents before 2026-07-06 and the Mac agent report no exit
// (termination_reason) and no restart count (failure_count): an exit the
// restart policy recovered from looks like a replacement there — the app
// stopped with no exit recorded, then running with no restart counted — and
// the Mac agent lists a crash loop with no count, as a replacement's
// container that has not started is listed. Until a record shows the device
// reports these, a run that started the app says it cannot tell (exit 0),
// never that another deployment replaced it; a follow ends with its own
// neutral notice, as before. An exit that stays is still a stop.
func TestNoExitReportingIsNotAReplacement(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	noCountLoop := appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 0)
	for _, tc := range []struct {
		name               string
		snapshots          []*agentpb.AppContainer
		attached, followed string
	}{
		{name: "stopped, then running again", snapshots: replaceSequence(createdStopped(), runningSnapshot(0)), attached: unreportedNotice, followed: followedNotice},
		{name: "crash-looping with no count", snapshots: replaceSequence(noCountLoop), attached: unreportedNotice, followed: followedNotice},
		{name: "stopped for the whole window", snapshots: replaceSequence(createdStopped()), attached: "Application app stopped.", followed: "Application app stopped."},
	} {
		for _, path := range []string{"attached", "follow"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				fake := &scriptedContainerClient{snapshots: tc.snapshots}
				conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, TelemetryService: &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				var err error
				want := tc.attached
				out := captureStderr(t, func() {
					if path == "attached" {
						err = streamRunContainerWithStarted(ctx, conn, &deploymentAckStream{remaining: 1, err: io.EOF}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, nil)
					} else {
						want = tc.followed
						err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
					}
				})
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				if strings.Count(out, "Application app") != 1 || !strings.Contains(out, want) {
					t.Fatalf("output %q, want exactly %q", out, want)
				}
				if strings.Contains(out, "was replaced by another deployment") {
					t.Fatalf("reported a replacement the device gave no sign of: %q", out)
				}
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none", got)
				}
			})
		}
	}
}

// The no-change fast path follows a running app it did not start, and its
// own lookup is the follow's baseline: taken before the follow starts, so a
// replacement cannot be mistaken for it.
func TestTryDeployFastPath_FollowIsBaselinedOnTheFastPathLookup(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	isolateFingerprintCache(t)
	cfg := &appconfig.AppConfig{AppID: "app"}
	imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 2),          // the fast path's lookup
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 2), // the follow's first poll
		appSnapshot("app", agentpb.AppRunningState_RUNNING, 0, "", 1),          // a fresh app, restarted once
	}}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
	conn := &grpcclient.AgentConnection{ContainerService: fastPathScriptedClient{fake}, TelemetryService: telemetry}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var done bool
	var err error
	out := captureStderr(t, func() {
		done, err = tryDeployFastPath(ctx, conn, cfg, "device", "inputs", runOptions{})
	})
	if !done || err != nil {
		t.Fatalf("done=%v err=%v, want the follow to end on the replacement", done, err)
	}
	if !strings.Contains(out, followedNotice) {
		t.Fatalf("missing the follow's notice: %q", out)
	}
}

// The device repro: an app that crashed once and was restarted by its restart
// policy (failure_count 1; the agent keeps its recorded exit, 1 / "crashed")
// runs unchanged, so `wendy run` follows it; another deployment replaces it,
// and the kill's own exit loses the race with the delete, so the follow finds
// the killed app listed with the stale crash. That crash is confirmed before
// it is reported, and the rest of the replace shows it was not this app's.
// A genuine crash is still reported, once it stays for the window or the
// restart policy restarts the app.
func TestFollowExistingContainer_StaleExitOfAReplacedApp(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	staleCrash := func(state agentpb.AppRunningState) *agentpb.AppContainer {
		return appSnapshot("app", state, 1, "crashed", 1)
	}
	for _, tc := range []struct {
		name      string
		base      appBaseline
		snapshots []*agentpb.AppContainer
		crash     string
		minTime   time.Duration
	}{
		{name: "stale exit, stopped", base: appBaseline{failures: 1, version: "1.0"}, snapshots: replaceSequence(withAppVersion(runningSnapshot(1), "1.0"),
			staleCrash(agentpb.AppRunningState_STOPPED), notListed, withAppVersion(createdStopped(), "1.0"), runningSnapshot(0))},
		{name: "stale exit, crash-looping", base: appBaseline{failures: 1, version: "1.0"}, snapshots: replaceSequence(withAppVersion(runningSnapshot(1), "1.0"),
			staleCrash(agentpb.AppRunningState_CRASH_LOOPING), notListed, appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 1), runningSnapshot(0))},
		{name: "stale exit, new version label", base: appBaseline{failures: 1, version: "1.0"}, snapshots: replaceSequence(withAppVersion(runningSnapshot(1), "1.0"),
			staleCrash(agentpb.AppRunningState_STOPPED), withAppVersion(createdStopped(), "2.0"), runningSnapshot(0))},
		// The two sequences measured on a device (baseline count 1): the
		// monitor counts the kill, so the new app is briefly listed running
		// with count 2 before its start resets it, and the kill's exit can
		// land late, on the new container.
		{name: "measured 1: stale exit, then the raised count", base: appBaseline{failures: 1}, snapshots: replaceSequence(runningSnapshot(1),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 2), runningSnapshot(2), runningSnapshot(0))},
		{name: "measured 2: not listed, then the raised count", base: appBaseline{failures: 1}, snapshots: replaceSequence(runningSnapshot(1),
			notListed, runningSnapshot(2), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		{name: "measured 2: landing on the late SIGKILL exit", base: appBaseline{failures: 1}, snapshots: replaceSequence(runningSnapshot(1),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		{name: "a genuine crash stays for the window", crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
		{name: "a genuine crash that stays, baseline 1", base: appBaseline{failures: 1}, crash: "exit code 3", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(1),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 1))},
		// A follow cannot tell a crash its restart policy recovered from from a
		// replacement (the device keeps earlier exits): once the app runs
		// again it reports the end neutrally, at any failure count.
		{name: "a crash restarted by the restart policy", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 0), runningSnapshot(1))},
		{name: "a crash restarted by the restart policy, baseline 1", base: appBaseline{failures: 1}, minTime: sigkillTestWindow,
			snapshots: replaceSequence(runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 1), runningSnapshot(2))},
		// The review's probe: the follow's poll lands between the task's stop
		// and the recording of its exit (the stale exit 1 is listed), then the
		// fresh exit, the restart policy's count, and the restarted app.
		{name: "probe: a crash caught before its exit was recorded, then restarted", base: appBaseline{failures: 1}, minTime: sigkillTestWindow,
			snapshots: replaceSequence(runningSnapshot(1),
				appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 1),
				appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 2), runningSnapshot(2))},
		// The device re-check of deea6bd4f: no restart counted before the
		// follow (baseline 0), though the container kept the stale exit 1 of
		// its first start. The replace lists it crash-looping with that exit,
		// then the new app running with the kill counted, which may reset or
		// stay: either way the follow ends neutrally.
		{name: "device: stale exit, baseline 0, count reset", snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 0), runningSnapshot(1), runningSnapshot(0))},
		{name: "device: stale exit, baseline 0, count stays", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 0), runningSnapshot(1))},
		{name: "device: stale exit, baseline 1, count reset", base: appBaseline{failures: 1}, snapshots: replaceSequence(runningSnapshot(1),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), runningSnapshot(2), runningSnapshot(1))},
		{name: "device: stale exit, baseline 1, count stays", base: appBaseline{failures: 1}, minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(1),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), runningSnapshot(2))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			// The follow's own polls come a second apart; time the decision
			// from the poll that found the app stopped.
			var stopped time.Time
			fake.onList = func(call int) {
				if call <= len(tc.snapshots) && tc.snapshots[call-1].GetRunningState() != agentpb.AppRunningState_RUNNING && stopped.IsZero() {
					stopped = time.Now()
				}
			}
			var err error
			var took time.Duration
			out := captureStderr(t, func() {
				err = followExistingContainer(ctx, &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, tc.base)
				took = time.Since(stopped)
			})
			if took < tc.minTime {
				t.Fatalf("decided %s after finding the app stopped, before the %s window ended", took, tc.minTime)
			}
			if tc.crash == "" {
				if err != nil || strings.Count(out, followedNotice) != 1 || strings.Contains(out, "was replaced by another deployment.") {
					t.Fatalf("err = %v, output %q; want nil and the follow's notice once", err, out)
				}
				return
			}
			if ErrorClass(err) != "app_crashed" || !strings.Contains(err.Error(), tc.crash) {
				t.Fatalf("err = %v, want app_crashed naming %s", err, tc.crash)
			}
			if strings.Contains(out, "replaced") {
				t.Fatalf("a crash reported as a replacement: %q", out)
			}
		})
	}
}

// A stopped app is listed before the agent records its exit. A run that finds
// it stopped with no exit recorded, and then the recorded exit, judges the app
// by that exit — a crash, or a clean stop — not as a replacement.
func TestAnExitRecordedAfterTheStopIsTheApps(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range []struct {
		name, path string
		record     *agentpb.AppContainer
		crash      string
	}{
		{name: "crash", path: "attached", record: appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), crash: "exit code 3"},
		{name: "crash", path: "follow", record: appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), crash: "exit code 3"},
		{name: "clean exit", path: "attached", record: appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)},
		{name: "clean exit", path: "follow", record: appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)},
	} {
		t.Run(tc.name+"/"+tc.path, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: replaceSequence(createdStopped(), tc.record)}
			conn := &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			out := captureStderr(t, func() {
				if tc.path == "attached" {
					err = attachedExitOutcome(ctx, conn, &appconfig.AppConfig{AppID: "app"})
				} else {
					err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
				}
			})
			if strings.Contains(out, "replaced") {
				t.Fatalf("reported a replacement: %q", out)
			}
			if tc.crash != "" {
				if ErrorClass(err) != "app_crashed" || !strings.Contains(err.Error(), tc.crash) {
					t.Fatalf("err = %v, want app_crashed naming %s", err, tc.crash)
				}
				return
			}
			if err != nil || !strings.Contains(out, "Application app stopped.") {
				t.Fatalf("err = %v, output %q; want the clean stop", err, out)
			}
		})
	}
}

// The same repro end to end: the fast path's lookup baselines the follow on
// failure_count 1.
func TestTryDeployFastPath_FollowSeesAReplacementPastAStaleExit(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	isolateFingerprintCache(t)
	cfg := &appconfig.AppConfig{AppID: "app"}
	imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	fake := &scriptedContainerClient{snapshots: replaceSequence(
		runningSnapshot(1), // the fast path's lookup
		runningSnapshot(1), // the follow's first poll
		appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 1), // the killed app, its stale exit
		notListed, createdStopped(), runningSnapshot(0))}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
	conn := &grpcclient.AgentConnection{ContainerService: fastPathScriptedClient{fake}, TelemetryService: telemetry}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var done bool
	var err error
	out := captureStderr(t, func() {
		done, err = tryDeployFastPath(ctx, conn, cfg, "device", "inputs", runOptions{})
	})
	if !done || err != nil {
		t.Fatalf("done=%v err=%v, want the follow to end on the replacement", done, err)
	}
	if !strings.Contains(out, followedNotice) || strings.Contains(out, "stopped unexpectedly") {
		t.Fatalf("output %q, want the follow's notice and no crash", out)
	}
}

// Ctrl-C (or SIGTERM) while the run is confirming a SIGKILL record ends it as
// a cancellation, never a success, and stops nothing: the app on the device
// may already be the other deployment's.
func TestAttachedExitOutcome_InterruptWhileConfirmingSIGKILL(t *testing.T) {
	shortenReplaceConfirm(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &scriptedContainerClient{
		snapshots: []*agentpb.AppContainer{appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0)},
		onList: func(call int) {
			if call == 2 {
				cancel()
			}
		},
	}
	conn := &grpcclient.AgentConnection{ContainerService: fake}
	start := time.Now()
	err := attachedExitOutcome(ctx, conn, &appconfig.AppConfig{AppID: "app"})
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("attachedExitOutcome = %v, want ErrUserCancelled", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s to notice the interrupt", took)
	}
	if stops := fake.stops(); len(stops) != 0 {
		t.Fatalf("stopped %v while the app may belong to another deployment", stops)
	}
}

func TestFollowExistingContainer_InterruptWhileConfirmingSIGKILL(t *testing.T) {
	shortenReplaceConfirm(t, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &scriptedContainerClient{
		snapshots: []*agentpb.AppContainer{appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0)},
		onList: func(call int) {
			if call == 2 {
				cancel()
			}
		},
	}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{})}}
	conn := &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}
	start := time.Now()
	err := followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("followExistingContainer = %v, want ErrUserCancelled", err)
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("took %s to notice the interrupt", took)
	}
	if stops := fake.stops(); len(stops) != 0 {
		t.Fatalf("stopped %v; following never stops the app", stops)
	}
}
