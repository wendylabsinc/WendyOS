package commands

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	logspb "go.opentelemetry.io/proto/otlp/logs/v1"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// untilStoppedStream acknowledges Started, then keeps streaming output until
// stopped is closed, then ends with io.EOF — the way the agent's stream ends
// when the app is stopped.
type untilStoppedStream struct {
	grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
	stopped chan struct{}
	started bool
}

func (s *untilStoppedStream) Recv() (*agentpb.RunContainerLayersResponse, error) {
	if !s.started {
		s.started = true
		return &agentpb.RunContainerLayersResponse{ResponseType: &agentpb.RunContainerLayersResponse_Started_{Started: &agentpb.RunContainerLayersResponse_Started{}}}, nil
	}
	select {
	case <-s.stopped:
		return nil, io.EOF
	case <-time.After(20 * time.Millisecond):
		return &agentpb.RunContainerLayersResponse{ResponseType: &agentpb.RunContainerLayersResponse_StdoutOutput{StdoutOutput: &agentpb.RunContainerLayersResponse_ConsoleOutput{Data: []byte("still booting\n")}}}, nil
	}
}

// followTelemetry is a log stream for followExistingContainer that delivers
// one empty batch and then stays open until the follow ends.
func followTelemetry() *runLogsFakeClient {
	return &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{}), delivered: make(chan struct{})}}
}

// listHook calls after(n) once its n-th ListContainers call (from 1) has its
// answer, so a test can act between two polls.
type listHook struct {
	*scriptedContainerClient
	calls atomic.Int32
	after func(n int32)
}

func (c *listHook) ListContainers(ctx context.Context, req *agentpb.ListContainersRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.ListContainersResponse], error) {
	stream, err := c.scriptedContainerClient.ListContainers(ctx, req, opts...)
	c.after(c.calls.Add(1))
	return stream, err
}

// endsOnCueStream acknowledges Started, then ends (io.EOF) once exit is
// closed — the app's task exiting on the test's cue — writing no output.
type endsOnCueStream struct {
	grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
	exit    chan struct{}
	started bool
}

func (s *endsOnCueStream) Recv() (*agentpb.RunContainerLayersResponse, error) {
	if !s.started {
		s.started = true
		return &agentpb.RunContainerLayersResponse{ResponseType: &agentpb.RunContainerLayersResponse_Started_{Started: &agentpb.RunContainerLayersResponse_Started{}}}, nil
	}
	select {
	case <-s.exit:
	case <-time.After(10 * time.Second): // a safety net for a broken test, not a cue
	}
	return nil, io.EOF
}

// exitAfterBaselinePoll gives fake an output stream that ends once the first
// ListContainers call — the gate's baseline poll — has been answered: the
// app's task exits after the check began, and every later poll sees the
// device after that exit, as on a device (the agent records an exit before it
// ends the task's output). after, if set, sees every call too. The run must
// use the returned client, and fake.stream for the chunk-diff path.
func exitAfterBaselinePoll(fake *scriptedContainerClient, after func(n int32)) *listHook {
	stream := &endsOnCueStream{exit: make(chan struct{})}
	fake.stream = stream
	return &listHook{scriptedContainerClient: fake, after: func(n int32) {
		if n == 1 {
			close(stream.exit)
		}
		if after != nil {
			after(n)
		}
	}}
}

// logsEndAfter is a telemetry client whose log stream ends (io.EOF) once
// after is closed, which makes followExistingContainer poll at once.
type logsEndAfter struct {
	agentpb.WendyTelemetryServiceClient
	after <-chan struct{}
}

func (c *logsEndAfter) StreamLogs(context.Context, *agentpb.StreamLogsRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.StreamLogsResponse], error) {
	return &logsEndAfterStream{after: c.after}, nil
}

type logsEndAfterStream struct {
	grpc.ServerStreamingClient[agentpb.StreamLogsResponse]
	after <-chan struct{}
}

func (s *logsEndAfterStream) Recv() (*agentpb.StreamLogsResponse, error) {
	<-s.after
	return nil, io.EOF
}

// Attached --wait-ready (PR #1882's semantics): a readiness failure fails the
// run instead of the historical warning, and stops the app when this run
// started it. A follow of an app it did not start fails without stopping it.
func TestAttachedWaitReadyStopsAnAppThatNeverBecomesReady(t *testing.T) {
	shortenWaitReadyPoll(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := testPort(t, ln)
	ln.Close() // nothing listens: the probe can never pass
	cfg := &appconfig.AppConfig{AppID: "app", Readiness: &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: port}}}
	opts := runOptions{waitReady: true, readinessTimeout: waitReadyTestWindow}

	for _, path := range []string{"chunk-diff", "registry", "follow"} {
		t.Run(path, func(t *testing.T) {
			stream := &untilStoppedStream{stopped: make(chan struct{})}
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{runningSnapshot(0)}, stream: stream}
			fake.onStop = func() { close(stream.stopped) }
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, AgentService: &fakeAgentVersionClient{err: errors.New("no version")}}
			switch path {
			case "chunk-diff":
				err = streamRunContainerWithStarted(context.Background(), conn, stream, cfg, opts, nil)
			case "registry":
				err = startExistingContainer(context.Background(), conn, cfg, opts)
			case "follow":
				// The followed app keeps running: the run must end on the
				// gate's failure (before this guard cancels it), not wait
				// for the app to stop, and must not stop an app it did not
				// start.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ctx, notes := withInterruptNotes(ctx)
				conn.TelemetryService = followTelemetry()
				err = followExistingContainer(ctx, conn, cfg, opts, appBaseline{})
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none: this run did not start the app", got)
				}
				if notes.outcome != interruptedAppLeftRunning {
					t.Fatalf("notes = %+v, want left running", notes)
				}
			}
			if ErrorClass(err) != "readiness_timeout" {
				t.Fatalf("err = %v, want readiness_timeout", err)
			}
			if got := fake.stops(); path != "follow" && (len(got) != 1 || got[0] != "app") {
				t.Fatalf("StopContainer calls = %v, want [app]", got)
			}
		})
	}
}

// A pass runs the host-side postStart work once, without a second probe.
func TestAttachedWaitReadyRunsHooksOnceReady(t *testing.T) {
	shortenWaitReadyPoll(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var opens atomic.Int32
	opened := make(chan struct{}, 1)
	previous := browserOpen
	t.Cleanup(func() { browserOpen = previous })
	browserOpen = func(string) error {
		opens.Add(1)
		select {
		case opened <- struct{}{}:
		default:
		}
		return nil
	}
	cfg := &appconfig.AppConfig{AppID: "app", Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementHTTP, Port: testPort(t, ln)}}}
	stream := &untilStoppedStream{stopped: make(chan struct{})}
	fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{runningSnapshot(0)}}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, AgentService: &fakeAgentVersionClient{resp: &agentpb.GetAgentVersionResponse{
		NetworkInterfaces: []*agentpb.NetworkInterface{{Name: "eth0", IpAddresses: []string{"127.0.0.1"}}},
	}}}
	go func() {
		select {
		case <-opened:
		case <-time.After(5 * time.Second):
		}
		close(stream.stopped) // the app exits once the browser opened
	}()
	var runErr error
	out := captureStderr(t, func() {
		runErr = streamRunContainerWithStarted(context.Background(), conn, stream, cfg, runOptions{waitReady: true}, nil)
	})
	if runErr != nil {
		t.Fatalf("err = %v, want nil", runErr)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("browser opened %d times, want exactly once after readiness", got)
	}
	if strings.Contains(out, "to be ready...") {
		t.Fatalf("the hook runner probed again after the gate passed:\n%s", out)
	}
}

// An app whose output ends on its own before it became ready exited: the gate,
// not the stream's end, decides the outcome, and a clean exit (code 0) inside
// the wait fails --wait-ready. The ended stream must not cancel the
// gate's last poll. Attached runs never add the JSON object to stdout.
func TestAttachedWaitReadyCleanExitBeforeReadyFails(t *testing.T) {
	shortenWaitReadyPoll(t)
	shortenReplaceConfirm(t, sigkillTestWindow) // a failure is confirmed before it is reported
	previous := jsonOutput
	t.Cleanup(func() { jsonOutput = previous })
	jsonOutput = true
	cfg := &appconfig.AppConfig{AppID: "app"}
	opts := runOptions{waitReady: true, readinessTimeout: 3 * time.Second}

	for _, path := range []string{"chunk-diff", "registry", "follow"} {
		t.Run(path, func(t *testing.T) {
			fake := &scriptedContainerClient{
				snapshots: []*agentpb.AppContainer{runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)},
			}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, nil)} // the app exits on its own
			var err error
			stdout := captureStdout(t, func() {
				switch path {
				case "chunk-diff":
					err = streamRunContainerWithStarted(context.Background(), conn, fake.stream, cfg, opts, nil)
				case "registry":
					err = startExistingContainer(context.Background(), conn, cfg, opts)
				case "follow":
					// The app's logs end right after the gate's first poll,
					// so the follow sees the exit (second poll) before the
					// gate's next poll can.
					listed := make(chan struct{})
					conn.ContainerService = &listHook{scriptedContainerClient: fake, after: func(n int32) {
						if n == 1 {
							close(listed)
						}
					}}
					conn.TelemetryService = &logsEndAfter{after: listed}
					err = followExistingContainer(context.Background(), conn, cfg, opts, appBaseline{})
				}
			})
			if ErrorClass(err) != "app_crashed" {
				t.Fatalf("err = %v, want app_crashed", err)
			}
			if !strings.Contains(err.Error(), "exited before becoming ready (exit code 0)") {
				t.Fatalf("error %q does not report the clean exit before ready", err)
			}
			if stdout != "" {
				t.Fatalf("attached --wait-ready wrote %q to stdout", stdout)
			}
			// A run that started the app stops it; a follow leaves it alone.
			wantStops := 1
			if path == "follow" {
				wantStops = 0
			}
			if got := fake.stops(); len(got) != wantStops {
				t.Fatalf("StopContainer calls = %v, want %d", got, wantStops)
			}
		})
	}
}

// A crash before ready is reported by the gate, which stops the app (so its
// restart policy cannot bring it back behind a failed run) — once the crash
// is confirmed: it stays for the window, or the restart policy restarts the
// app.
func TestAttachedWaitReadyCrashBeforeReadyFailsViaTheGate(t *testing.T) {
	shortenWaitReadyPoll(t)
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, tc := range []struct {
		name      string
		snapshots []*agentpb.AppContainer
		minTime   time.Duration
	}{
		{name: "the crash stays", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
		// The restart's raised count must last the window: during a replace
		// the agent briefly lists the new app with the kill counted.
		{name: "restarted by the restart policy", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 3, "crashed", 0), runningSnapshot(1))},
		{name: "found restarted by the restart policy", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0), runningSnapshot(1))},
		// The review's probe: the gate's poll lands between the task's stop
		// and the recording of its exit, seeing the previous exit (143) or
		// none; the fresh exit follows, and it is what the run reports.
		{name: "probe: a stale exit, then the fresh one", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 143, "crashed", 0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
		{name: "no exit yet, then the fresh one", minTime: sigkillTestWindow, snapshots: replaceSequence(runningSnapshot(0),
			createdStopped(), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0))},
	} {
		for _, path := range []string{"chunk-diff", "registry"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				fake := &scriptedContainerClient{snapshots: tc.snapshots}
				conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, nil)}
				cfg, opts := &appconfig.AppConfig{AppID: "app"}, runOptions{waitReady: true, readinessTimeout: 3 * time.Second}
				var err error
				start := time.Now()
				out := captureStderr(t, func() {
					if path == "chunk-diff" {
						err = streamRunContainerWithStarted(context.Background(), conn, fake.stream, cfg, opts, nil)
					} else {
						err = startExistingContainer(context.Background(), conn, cfg, opts)
					}
				})
				if ErrorClass(err) != "app_crashed" {
					t.Fatalf("err = %v, want app_crashed", err)
				}
				if !strings.Contains(err.Error(), "exit code 3") && !strings.Contains(err.Error(), "restarted") {
					t.Fatalf("error %q names neither the exit code nor the restart", err)
				}
				if got := fake.stops(); len(got) != 1 || got[0] != "app" {
					t.Fatalf("StopContainer calls = %v, want [app] (the gate's stop)", got)
				}
				if strings.Contains(out, "replaced") {
					t.Fatalf("a crash reported as a replacement:\n%s", out)
				}
				if took := time.Since(start); took < tc.minTime {
					t.Fatalf("reported after %s, before the %s confirmation window ended", took, tc.minTime)
				}
			})
		}
	}
}

// replaceSequence scripts ListContainers across another deployment's
// replace of the app, as the agent lists it: the old app running, the SIGKILL
// record of its task (optional: its recording races the container's delete),
// no app while the new image is prepared, the new container created but not
// started (stopped with no exit recorded, or crash-looping while the old
// registration's count is above 0), and the new app running with a count
// reset to 0.
func replaceSequence(before *agentpb.AppContainer, rest ...*agentpb.AppContainer) []*agentpb.AppContainer {
	return append([]*agentpb.AppContainer{before}, rest...)
}

// The records of replaceSequence. notListed is the app missing from the list.
var notListed *agentpb.AppContainer

func killRecord() *agentpb.AppContainer {
	return appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0)
}

func createdStopped() *agentpb.AppContainer {
	return appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "", 0)
}

func createdLooping() *agentpb.AppContainer {
	return appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 1)
}

func withAppVersion(c *agentpb.AppContainer, version string) *agentpb.AppContainer {
	c.AppVersion = version
	return c
}

// Another deployment can replace the app while an attached --wait-ready run
// checks it: the replace kills this run's task, which ends the run's output,
// deletes the container, prepares the image and creates and starts the new
// one. Whatever the gate sees along the way, the app running now is the
// other deployment's: the gate must not stop it (a stop issued while the new
// container is created stops it once it exists), and the run reports the
// replacement once and succeeds.
func TestAttachedWaitReadyLeavesAReplacementRunning(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := testPort(t, closed)
	closed.Close() // nothing listens: the probe can never pass
	for _, tc := range []struct {
		name      string
		cfg       *appconfig.AppConfig
		snapshots []*agentpb.AppContainer
	}{
		{name: "the whole replace sequence", snapshots: replaceSequence(runningSnapshot(0), killRecord(), notListed, notListed, createdStopped(), runningSnapshot(0))},
		{name: "no SIGKILL record: not listed, then running", snapshots: replaceSequence(runningSnapshot(0), notListed, notListed, runningSnapshot(0))},
		{name: "no SIGKILL record: not listed, then created", snapshots: replaceSequence(runningSnapshot(0), notListed, createdStopped(), runningSnapshot(0))},
		{name: "created, not started, listed as crash-looping", snapshots: replaceSequence(runningSnapshot(0), createdLooping(), runningSnapshot(0))},
		{name: "crash-looping SIGKILL record, then running", snapshots: replaceSequence(runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 1), runningSnapshot(0))},
		// The kill's exit lost the race with the delete, so the killed app is
		// listed with the exit it recorded before: a stale crash (the agent
		// never clears one), from a start of an existing container.
		{name: "a stale recorded crash, then the rest of the replace", snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 0), notListed, createdStopped(), runningSnapshot(0))},
		{name: "a stale recorded crash, then the new container created", snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 0), createdStopped(), runningSnapshot(0))},
		{name: "a stale crash-loop record, then running", snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 0), runningSnapshot(0))},
		// The sequences measured on a device: the restart monitor counts the
		// kill, so the new app is briefly listed running with a raised count
		// before its start resets it, and the kill's exit can land late, on
		// the new container. The gate must not stop the new app on that
		// count, including when its own poll finds it ("restarted").
		{name: "measured 1: stale exit, then the raised count", snapshots: replaceSequence(runningSnapshot(0),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 1), runningSnapshot(1), runningSnapshot(0))},
		{name: "measured 2: not listed, then the raised count", snapshots: replaceSequence(runningSnapshot(0),
			notListed, runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		{name: "measured 2: the gate finds the raised count", snapshots: replaceSequence(runningSnapshot(0),
			runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		// Its task gone and nothing of it listed for the whole window: the
		// new image is still being prepared.
		{name: "not listed for the whole window", snapshots: replaceSequence(runningSnapshot(0), notListed)},
		// The gate's first poll showed a restart counted, so the device
		// reports restarts: the count reset to 0 once the output ended is a
		// replacement's start.
		{name: "running with the count reset after one was counted", snapshots: replaceSequence(runningSnapshot(1), runningSnapshot(0))},
		// The new app runs but does not accept connections yet: the check
		// ends as soon as the output does, not at the probe deadline. (A
		// device that shows no sign of reporting exits — only the new app
		// running, or the app stopped with no exit and then running — is
		// TestAttachedWaitReadyWithoutExitReporting's.)
		{
			name:      "the new app running, not listening yet",
			cfg:       &appconfig.AppConfig{AppID: "app", Readiness: &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: closedPort}}},
			snapshots: replaceSequence(runningSnapshot(0), killRecord(), runningSnapshot(0)),
		},
		{name: "another version's container", cfg: &appconfig.AppConfig{AppID: "app", Version: "1.0"}, snapshots: replaceSequence(withAppVersion(runningSnapshot(0), "1.0"), withAppVersion(createdStopped(), "2.0"))},
		{name: "another version's crash", cfg: &appconfig.AppConfig{AppID: "app", Version: "1.0"}, snapshots: replaceSequence(withAppVersion(runningSnapshot(0), "1.0"), withAppVersion(appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 0), "2.0"))},
	} {
		for _, path := range []string{"chunk-diff", "registry"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				cfg := tc.cfg
				if cfg == nil {
					cfg = &appconfig.AppConfig{AppID: "app"}
				}
				fake := &scriptedContainerClient{snapshots: tc.snapshots}
				conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, nil), AgentService: &fakeAgentVersionClient{err: errors.New("no version")}}
				opts := runOptions{waitReady: true, readinessTimeout: 10 * time.Second}
				var runErr error
				start := time.Now()
				out := captureStderr(t, func() {
					if path == "chunk-diff" {
						runErr = streamRunContainerWithStarted(context.Background(), conn, fake.stream, cfg, opts, nil)
					} else {
						runErr = startExistingContainer(context.Background(), conn, cfg, opts)
					}
				})
				if runErr != nil {
					t.Fatalf("err = %v, want nil: the app was replaced", runErr)
				}
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none: the app on the device is another deployment's", got)
				}
				if n := strings.Count(out, "Application app was replaced by another deployment."); n != 1 {
					t.Fatalf("replaced notice printed %d times, want once:\n%s", n, out)
				}
				if strings.Contains(out, "did not become ready") || strings.Contains(out, "stopped.") || strings.Contains(out, "is ready") {
					t.Fatalf("a replacement reported as this run's outcome:\n%s", out)
				}
				// The gate checks as soon as the output ends, not at its next
				// poll, let alone at the 10s deadline.
				if took := time.Since(start); took >= waitReadyPollInterval {
					t.Fatalf("took %s: the check must run as soon as the output ends", took)
				}
			})
		}
	}
}

// An app stopped with no exit recorded for the whole window is not a
// replacement: on agents with exit reporting that is a stop by the user (the
// agent hides that exit on purpose). The check fails as before, but the gate
// does not stop the app: nothing of it runs, and a replacement's container
// that has not started yet looks the same.
func TestAttachedWaitReadyDoesNotStopAnAppStoppedWithNoExitRecorded(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	for _, path := range []string{"chunk-diff", "registry"} {
		t.Run(path, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{runningSnapshot(0), createdStopped()}}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, nil)}
			cfg, opts := &appconfig.AppConfig{AppID: "app"}, runOptions{waitReady: true, readinessTimeout: 10 * time.Second}
			var err error
			out := captureStderr(t, func() {
				if path == "chunk-diff" {
					err = streamRunContainerWithStarted(context.Background(), conn, fake.stream, cfg, opts, nil)
				} else {
					err = startExistingContainer(context.Background(), conn, cfg, opts)
				}
			})
			if ErrorClass(err) != "app_crashed" || !strings.Contains(err.Error(), "no exit status was recorded") {
				t.Fatalf("err = %v, want app_crashed with no exit status", err)
			}
			if got := fake.stops(); len(got) != 0 {
				t.Fatalf("StopContainer calls = %v, want none", got)
			}
			if strings.Contains(out, "replaced") || !strings.Contains(out, "Not stopping app") {
				t.Fatalf("want the not-stopping line and no replacement:\n%s", out)
			}
		})
	}
}

// On a device that shows no sign of reporting exits or restart counts (Go
// agents before 2026-07-06, the Mac agent), an attached --wait-ready run
// cannot tell an exit its restart policy recovered from from a replacement
// by another deployment: the app stopped with no exit recorded and then
// running with no restart counted, already running again when the check
// looks after the output ended, or crash-looping with no count. Such an end
// fails the check as not_ready — never exit 0 as a replacement, nor a crash
// — and the run leaves the app alone: it may be another deployment's.
func TestAttachedWaitReadyWithoutExitReporting(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := testPort(t, closed)
	closed.Close() // nothing listens: the probe can never pass
	for _, tc := range []struct {
		name      string
		cfg       *appconfig.AppConfig
		snapshots []*agentpb.AppContainer
	}{
		{name: "stopped, then running again", snapshots: replaceSequence(runningSnapshot(0), createdStopped(), runningSnapshot(0))},
		{name: "running again when the output ended", snapshots: replaceSequence(runningSnapshot(0))},
		{
			name:      "running again when the output ended, a probe that cannot pass",
			cfg:       &appconfig.AppConfig{AppID: "app", Readiness: &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: closedPort}}},
			snapshots: replaceSequence(runningSnapshot(0)),
		},
		{name: "crash-looping with no count", snapshots: replaceSequence(runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 0))},
	} {
		for _, path := range []string{"chunk-diff", "registry"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				cfg := tc.cfg
				if cfg == nil {
					cfg = &appconfig.AppConfig{AppID: "app"}
				}
				fake := &scriptedContainerClient{snapshots: tc.snapshots}
				conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, nil), AgentService: &fakeAgentVersionClient{err: errors.New("no version")}}
				opts := runOptions{waitReady: true, readinessTimeout: 10 * time.Second}
				var runErr error
				start := time.Now()
				out := captureStderr(t, func() {
					if path == "chunk-diff" {
						runErr = streamRunContainerWithStarted(context.Background(), conn, fake.stream, cfg, opts, nil)
					} else {
						runErr = startExistingContainer(context.Background(), conn, cfg, opts)
					}
				})
				if ErrorClass(runErr) != "readiness_timeout" || !strings.Contains(runErr.Error(), "did not report how it exited") {
					t.Fatalf("err = %v, want not_ready: the device did not report how the app exited", runErr)
				}
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none: the app may be another deployment's", got)
				}
				if strings.Contains(out, "replaced by another deployment") || !strings.Contains(out, "Not stopping app") {
					t.Fatalf("want the not-stopping line and no replacement:\n%s", out)
				}
				// Decided within the confirmation window, not at the deadline.
				if took := time.Since(start); took >= waitReadyPollInterval {
					t.Fatalf("took %s: the check must end as soon as the output does", took)
				}
			})
		}
	}
}

// The gate's replacement sign that needs exit reporting — the app running
// with no restart counted past the baseline once the run's task ended — is a
// replacement only after a record showed the agent reports exits; the other
// signs need no such record.
func TestGateTargetForeignNeedsExitReporting(t *testing.T) {
	started := gateTarget{}
	for _, tc := range []struct {
		name      string
		target    gateTarget
		c         *agentpb.AppContainer
		taskEnded bool
		want      appVerdict
	}{
		{name: "running again after the task ended, no exit reporting seen", target: started, c: runningSnapshot(0), taskEnded: true, want: appExitUnreported},
		{name: "running again after the task ended, a restart count seen", target: gateTarget{base: appBaseline{}.seeing(runningSnapshot(1))}, c: runningSnapshot(0), taskEnded: true, want: appWasReplaced},
		{name: "running again after the task ended, an exit seen", target: gateTarget{base: appBaseline{}.seeing(killRecord())}, c: runningSnapshot(0), taskEnded: true, want: appWasReplaced},
		{name: "running while the task runs", target: started, c: runningSnapshot(0), want: appOwn},
		{name: "running with a restart counted after the task ended", target: started, c: runningSnapshot(1), taskEnded: true, want: appOwn},
		{name: "a follow's count below its baseline", target: gateTarget{base: appBaseline{failures: 2}}, c: runningSnapshot(1), want: appWasReplaced},
		{name: "another version", target: gateTarget{base: appBaseline{version: "1.0"}}, c: withAppVersion(runningSnapshot(0), "2.0"), want: appWasReplaced},
		{name: "stopped with no exit recorded", target: started, c: createdStopped(), taskEnded: true, want: appOwn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.target.foreign(tc.c, tc.taskEnded); got != tc.want {
				t.Fatalf("foreign = %v, want %v", got, tc.want)
			}
		})
	}
}

// A check that passes as the run's own task ends may have probed another
// deployment's app: the gate looks again before the host-side hooks run, and
// never runs them for a replacement — nor for an app it cannot tell from one
// because the device shows no sign of reporting exits, which fails the check
// instead (as not_ready: the app is left alone).
func TestReadinessGateRunsNoHooksForAReplacement(t *testing.T) {
	shortenWaitReadyPoll(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() // the probe passes
	for _, tc := range []struct {
		name      string
		snapshots []*agentpb.AppContainer
		replaced  bool
	}{
		// Poll 4 is the gate's look after the pass: the replace's kill.
		{name: "the kill recorded, then the new app", replaced: true, snapshots: []*agentpb.AppContainer{
			runningSnapshot(0), runningSnapshot(0), runningSnapshot(0), killRecord(), runningSnapshot(0)}},
		{name: "no sign the device reports exits", snapshots: []*agentpb.AppContainer{runningSnapshot(0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortenReplaceConfirm(t, sigkillTestWindow)
			ended := make(chan struct{})
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			// Poll 1 is the baseline, poll 2 the first tick's, poll 3 the one
			// that confirms the probe's pass: the run's task ends while it is
			// answered.
			hook := &listHook{scriptedContainerClient: fake, after: func(n int32) {
				if n == 3 {
					close(ended)
				}
			}}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: hook, AgentService: &fakeAgentVersionClient{err: errors.New("no version")}}
			cfg := &appconfig.AppConfig{AppID: "app", Readiness: &appconfig.ReadinessConfig{TCPSocket: &appconfig.TCPSocketProbe{Port: testPort(t, ln)}}}
			var hooks atomic.Int32
			var gate *readinessGate
			out := captureStderr(t, func() {
				gate = startReadinessGate(context.Background(), conn, cfg, runOptions{waitReady: true, readinessTimeout: 10 * time.Second},
					gateTarget{stopOnFailure: true, base: startedAppBaseline(cfg), taskEnded: ended}, func() { hooks.Add(1) })
				gate.wait()
			})
			if tc.replaced {
				if !gate.Replaced() || gate.Err() != nil {
					t.Fatalf("replaced = %v, err = %v; want a replacement", gate.Replaced(), gate.Err())
				}
			} else if gate.Replaced() || ErrorClass(gate.Err()) != "readiness_timeout" || !strings.Contains(out, "Not stopping app") {
				t.Fatalf("replaced = %v, err = %v; want not_ready, and the app left alone:\n%s", gate.Replaced(), gate.Err(), out)
			}
			if got := hooks.Load(); got != 0 {
				t.Fatalf("hooks ran %d times for an app that may be another deployment's", got)
			}
			if got := fake.stops(); len(got) != 0 {
				t.Fatalf("StopContainer calls = %v, want none", got)
			}
			if strings.Contains(out, "is ready") {
				t.Fatalf("reported the app as ready:\n%s", out)
			}
		})
	}
}

// A follow's gate that sees the followed app replaced — or crash and run
// again, which a follow cannot tell apart — ends neutrally (the follow's
// notice, nil), not as a crash or not_ready: records are judged against the
// follow's baseline (failure_count 2), and the app on the device is left
// alone.
func TestFollowWaitReadyReportsAReplacement(t *testing.T) {
	shortenWaitReadyPoll(t)
	shortenReplaceConfirm(t, sigkillTestWindow)
	withOldCount := appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 0, "", 2)
	for _, tc := range []struct {
		name      string
		snapshots []*agentpb.AppContainer
	}{
		// Poll 1 is the gate's baseline; the gate's and the follow's first
		// polls come one poll interval later.
		{name: "SIGKILL records, then running", snapshots: replaceSequence(runningSnapshot(2),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 3), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 3), runningSnapshot(0))},
		{name: "the whole replace sequence", snapshots: replaceSequence(runningSnapshot(2),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 2), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 137, "crashed", 2),
			notListed, notListed, withOldCount, runningSnapshot(0))},
		{name: "not listed, then created with the old count", snapshots: replaceSequence(runningSnapshot(2), notListed, notListed, withOldCount, runningSnapshot(0))},
		// The killed app listed with a stale recorded exit (the kill's own
		// lost the race with the delete).
		{name: "a stale recorded crash, then the rest of the replace", snapshots: replaceSequence(runningSnapshot(2),
			appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 2), appSnapshot("app", agentpb.AppRunningState_STOPPED, 1, "crashed", 2),
			notListed, withOldCount, runningSnapshot(0))},
		// A start reset the count; the restart policy only raises it.
		{name: "running with a count below the baseline", snapshots: replaceSequence(runningSnapshot(2), runningSnapshot(0))},
		// Measured on a device: the new app listed with the kill counted
		// before its start resets the count.
		{name: "measured: the raised count, then reset", snapshots: replaceSequence(runningSnapshot(2),
			runningSnapshot(3), runningSnapshot(3), appSnapshot("app", agentpb.AppRunningState_STOPPED, 137, "crashed", 0), runningSnapshot(0))},
		// The device re-check: a stale exit, then the app running with the
		// count raised for the whole window.
		{name: "a stale exit, then running with the count raised", snapshots: replaceSequence(runningSnapshot(2),
			appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 2), appSnapshot("app", agentpb.AppRunningState_CRASH_LOOPING, 1, "crashed", 2), runningSnapshot(3))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &scriptedContainerClient{snapshots: tc.snapshots}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, TelemetryService: followTelemetry()}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var err error
			out := captureStderr(t, func() {
				err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{waitReady: true, readinessTimeout: 5 * time.Second}, appBaseline{failures: 2})
			})
			if err != nil {
				t.Fatalf("err = %v, want nil: the app was replaced", err)
			}
			if got := fake.stops(); len(got) != 0 {
				t.Fatalf("StopContainer calls = %v, want none", got)
			}
			if n := strings.Count(out, followedNotice); n != 1 || strings.Contains(out, "was replaced by another deployment.") {
				t.Fatalf("the follow's notice printed %d times, want once:\n%s", n, out)
			}
		})
	}
}

// A followed app that crashes during --wait-ready and stays stopped with its
// exit recorded for the whole window is still reported as crashed, and not
// stopped: this run did not start it.
func TestFollowWaitReadyReportsACrashThatStays(t *testing.T) {
	shortenWaitReadyPoll(t)
	shortenReplaceConfirm(t, sigkillTestWindow)
	fake := &scriptedContainerClient{snapshots: replaceSequence(runningSnapshot(1), appSnapshot("app", agentpb.AppRunningState_STOPPED, 3, "crashed", 1))}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake, TelemetryService: followTelemetry()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	out := captureStderr(t, func() {
		err = followExistingContainer(ctx, conn, &appconfig.AppConfig{AppID: "app"}, runOptions{waitReady: true, readinessTimeout: 5 * time.Second}, appBaseline{failures: 1})
	})
	if ErrorClass(err) != "app_crashed" || !strings.Contains(err.Error(), "exit code 3") {
		t.Fatalf("err = %v, want app_crashed naming exit code 3", err)
	}
	if got := fake.stops(); len(got) != 0 {
		t.Fatalf("StopContainer calls = %v, want none", got)
	}
	if strings.Contains(out, "replaced") {
		t.Fatalf("a crash reported as a possible replacement:\n%s", out)
	}
}

// Ctrl-C while the gate is still waiting ends the run as a cancellation: the
// gate stands down without stopping anything, so an attached run stops its
// app exactly once and a follow leaves the app it did not start running.
func TestAttachedWaitReadyInterruptStopsTheAppOnce(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "app"}
	opts := runOptions{waitReady: true, readinessTimeout: 30 * time.Second}

	for _, path := range []string{"chunk-diff", "registry", "follow"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, notes := withInterruptNotes(ctx)
			stream := &interruptOnSecondRecvStream{ctx: ctx, interrupt: cancel}
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{runningSnapshot(0)}, stream: stream}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
			var err error
			wantStops, wantOutcome := []string{"app"}, interruptedAppStopped
			switch path {
			case "chunk-diff":
				err = streamRunContainerWithStarted(ctx, conn, stream, cfg, opts, nil)
			case "registry":
				err = startExistingContainer(ctx, conn, cfg, opts)
			case "follow":
				telemetry := followTelemetry()
				go func() {
					<-telemetry.stream.delivered
					cancel()
				}()
				conn.TelemetryService = telemetry
				err = followExistingContainer(ctx, conn, cfg, opts, appBaseline{})
				wantStops, wantOutcome = nil, interruptedAppLeftRunning
			}
			if !errors.Is(err, ErrUserCancelled) {
				t.Fatalf("err = %v, want ErrUserCancelled", err)
			}
			if got := fake.stops(); len(got) != len(wantStops) || (len(got) == 1 && got[0] != wantStops[0]) {
				t.Fatalf("StopContainer calls = %v, want %v", got, wantStops)
			}
			if notes.outcome != wantOutcome {
				t.Fatalf("notes = %+v, want outcome %v", notes, wantOutcome)
			}
		})
	}
}

// Ctrl-C while the run waits for the gate's verdict after the app's output
// ended is still a cancellation (ErrUserCancelled): never a nil "stopped"
// success. It stops nothing: the task a run started has exited (its output
// ended), and a follow never stops the app.
func TestAttachedWaitReadyInterruptWhileAwaitingTheGate(t *testing.T) {
	cfg := &appconfig.AppConfig{AppID: "app"}
	opts := runOptions{waitReady: true, readinessTimeout: 30 * time.Second}

	for _, path := range []string{"chunk-diff", "follow"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, notes := withInterruptNotes(ctx)
			stream := &deploymentAckStream{remaining: 1, err: io.EOF} // the output ends at once
			fake := &scriptedContainerClient{
				snapshots: []*agentpb.AppContainer{runningSnapshot(0), appSnapshot("app", agentpb.AppRunningState_STOPPED, 0, "exited", 0)},
				stream:    stream,
			}
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: fake}
			var err error
			switch path {
			case "chunk-diff":
				// Poll 1 is the gate's baseline, after which the output ends;
				// poll 2 is the check the gate makes at once: interrupt then.
				conn.ContainerService = exitAfterBaselinePoll(fake, func(n int32) {
					if n == 2 {
						cancel()
					}
				})
				err = streamRunContainerWithStarted(ctx, conn, fake.stream, cfg, opts, nil)
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none: the run's task had exited", got)
				}
				if notes.outcome != interruptedAppLeftRunning {
					t.Fatalf("notes = %+v, want left running", notes)
				}
			case "follow":
				// Poll 1 is the gate's baseline; the logs then end, so poll 2
				// is the follow seeing the exit and waiting for the gate;
				// poll 3 is the gate's first tick a second later: interrupt
				// then.
				listed := make(chan struct{})
				conn.ContainerService = &listHook{scriptedContainerClient: fake, after: func(n int32) {
					switch n {
					case 1:
						close(listed)
					case 3:
						cancel()
					}
				}}
				conn.TelemetryService = &logsEndAfter{after: listed}
				err = followExistingContainer(ctx, conn, cfg, opts, appBaseline{})
				if got := fake.stops(); len(got) != 0 {
					t.Fatalf("StopContainer calls = %v, want none", got)
				}
				if notes.outcome != interruptedAppLeftRunning {
					t.Fatalf("notes = %+v, want left running", notes)
				}
			}
			if !errors.Is(err, ErrUserCancelled) {
				t.Fatalf("err = %v, want ErrUserCancelled", err)
			}
		})
	}
}

// Another deployment replaces the app while an attached --wait-ready run
// checks it: the kill ends the run's output, and the gate confirms the kill's
// record. Ctrl-C or SIGTERM during that confirmation ends the run as a
// cancellation and stops nothing: the task the run started has exited, and
// the app the device runs now may be the other deployment's — a stop issued
// while its container is being created waits for it and then stops it.
func TestAttachedWaitReadyInterruptWhileConfirmingStopsNothing(t *testing.T) {
	shortenReplaceConfirm(t, 2*time.Second)
	for _, path := range []string{"chunk-diff", "registry"} {
		t.Run(path, func(t *testing.T) {
			cfg := &appconfig.AppConfig{AppID: "app"}
			opts := runOptions{waitReady: true, readinessTimeout: 30 * time.Second}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, notes := withInterruptNotes(ctx)
			fake := &scriptedContainerClient{snapshots: []*agentpb.AppContainer{
				runningSnapshot(0), // the gate's baseline
				killRecord(),       // the replace's kill, recorded before the output ended
				killRecord(),       // still being confirmed
			}}
			// Poll 1 is the gate's baseline, after which the output ends; poll
			// 2 is the check the gate makes at once, poll 3 the confirmation's
			// first: interrupt then.
			conn := &grpcclient.AgentConnection{Host: "127.0.0.1", ContainerService: exitAfterBaselinePoll(fake, func(n int32) {
				if n == 3 {
					cancel()
				}
			})}
			var err error
			_ = captureStderr(t, func() {
				if path == "chunk-diff" {
					err = streamRunContainerWithStarted(ctx, conn, fake.stream, cfg, opts, nil)
				} else {
					err = startExistingContainer(ctx, conn, cfg, opts)
				}
			})
			if !errors.Is(err, ErrUserCancelled) {
				t.Fatalf("err = %v, want ErrUserCancelled", err)
			}
			if got := fake.stops(); len(got) != 0 {
				t.Fatalf("StopContainer calls = %v, want none: the run's task had exited", got)
			}
			if notes.outcome != interruptedAppLeftRunning || notes.app != "app" {
				t.Fatalf("notes = %+v, want app left running", notes)
			}
		})
	}
}
