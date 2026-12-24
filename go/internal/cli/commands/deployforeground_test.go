package commands

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type deploymentAckStream struct {
	grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
	remaining   int
	err         error
	beforeError func()
}

func (s *deploymentAckStream) Recv() (*agentpb.RunContainerLayersResponse, error) {
	if s.remaining > 0 {
		s.remaining--
		return &agentpb.RunContainerLayersResponse{ResponseType: &agentpb.RunContainerLayersResponse_Started_{Started: &agentpb.RunContainerLayersResponse_Started{}}}, nil
	}
	if s.beforeError != nil {
		s.beforeError()
	}
	return nil, s.err
}

func TestStreamRunContainer_CommitsDeploymentBeforeLogCancellation(t *testing.T) {
	isolateFingerprintCache(t)
	cfg := &appconfig.AppConfig{AppID: "ack-app"}
	calls := 0
	stream := &deploymentAckStream{remaining: 2, err: context.Canceled, beforeError: func() {
		fp, ok := imagebuild.LoadDeployFingerprint(cfg.AppID, "device")
		if !ok || fp.InputHash != "inputs" || len(fp.LayerDiffIDs) != 1 {
			t.Fatal("deployment was not recorded before log streaming")
		}
	}}
	err := streamRunContainerWithStarted(context.Background(), &grpcclient.AgentConnection{}, stream, cfg, runOptions{}, func() {
		calls++
		imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err=%v, commits=%d; want cancellation and one commit", err, calls)
	}
	// Cancellation must leave a usable fingerprint for the next invocation.
	client := &fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_RUNNING, presentLayers: map[string]bool{"layer": true}}
	done, err := tryDeployFastPath(context.Background(), &grpcclient.AgentConnection{ContainerService: client}, cfg, "device", "inputs", runOptions{detach: true})
	if !done || err != nil {
		t.Fatalf("next run did not reuse deployment: %v, %v", done, err)
	}
}

func TestStreamRunContainer_DoesNotCommitBeforeStarted(t *testing.T) {
	for _, recvErr := range []error{io.EOF, context.Canceled, errors.New("startup failed")} {
		t.Run(recvErr.Error(), func(t *testing.T) {
			committed := false
			err := streamRunContainerWithStarted(context.Background(), &grpcclient.AgentConnection{}, &deploymentAckStream{err: recvErr}, &appconfig.AppConfig{AppID: "unstarted"}, runOptions{}, func() { committed = true })
			if err == nil || committed {
				t.Fatalf("err=%v committed=%v", err, committed)
			}
		})
	}
}

func TestStreamRunContainer_DetachedCommitsAtStarted(t *testing.T) {
	calls := 0
	err := streamRunContainerWithStarted(context.Background(), &grpcclient.AgentConnection{}, &deploymentAckStream{remaining: 1, err: errors.New("must not read logs")}, &appconfig.AppConfig{AppID: "detached"}, runOptions{detach: true}, func() { calls++ })
	if err != nil || calls != 1 {
		t.Fatalf("err=%v commits=%d", err, calls)
	}
}

type foregroundFastPathClient struct {
	fastPathContainerClient
	stream grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
}

func (f *foregroundFastPathClient) AttachContainer(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[agentpb.AttachContainerRequest, agentpb.RunContainerLayersResponse], error) {
	return nil, status.Error(codes.Unimplemented, "old agent")
}
func (f *foregroundFastPathClient) StartContainer(ctx context.Context, _ *agentpb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse], error) {
	f.startCalls++
	f.startCtx = ctx
	return f.stream, nil
}

func TestTryDeployFastPath_AttachedStoppedRunsHostLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses touch")
	}
	shortenReplaceConfirm(t, sigkillTestWindow) // its exit lists as a stop with no exit recorded
	isolateFingerprintCache(t)
	sentinel := filepath.Join(t.TempDir(), "ready-hook")
	cfg := &appconfig.AppConfig{AppID: "foreground-app", Hooks: &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{CLI: fmt.Sprintf("touch %q", sentinel)}}}
	imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	fake := &foregroundFastPathClient{fastPathContainerClient: fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_STOPPED, presentLayers: map[string]bool{"layer": true}}, stream: &attachedRunStream{waitFor: sentinel, deadline: time.Now().Add(10 * time.Second)}}
	conn := &grpcclient.AgentConnection{Host: "localhost", ContainerService: fake}
	done, err := tryDeployFastPath(context.Background(), conn, cfg, "device", "inputs", runOptions{})
	if !done || err != nil || fake.startCalls != 1 {
		t.Fatalf("done=%v err=%v starts=%d", done, err, fake.startCalls)
	}
	waitForFile(t, sentinel, time.Second)
}

func TestTryDeployFastPath_AttachedStartFailureDoesNotRebuild(t *testing.T) {
	isolateFingerprintCache(t)
	cfg := &appconfig.AppConfig{AppID: "failed-app"}
	imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	fake := &foregroundFastPathClient{fastPathContainerClient: fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_STOPPED, presentLayers: map[string]bool{"layer": true}}, stream: &deploymentAckStream{err: errors.New("start failed")}}
	done, err := tryDeployFastPath(context.Background(), &grpcclient.AgentConnection{ContainerService: fake}, cfg, "device", "inputs", runOptions{})
	if !done || err == nil {
		t.Fatalf("done=%v err=%v; must surface failure without rebuilding", done, err)
	}
}

func TestTryDeployFastPath_AttachedRunningPreservesTaskAndFollowsLogs(t *testing.T) {
	isolateFingerprintCache(t)
	cfg := &appconfig.AppConfig{AppID: "running-app", Hooks: &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{OpenURL: "http://example.test"}}}
	imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
	fake := &fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_RUNNING, presentLayers: map[string]bool{"layer": true}}
	telemetry := &watchTelemetryClient{}
	conn := &grpcclient.AgentConnection{Host: "127.0.0.1", AgentService: &lifecycleFakeAgentClient{}, ContainerService: fake}
	conn.TelemetryService = telemetry
	opened := make(chan struct{}, 1)
	previous := browserOpen
	browserOpen = func(string) error { opened <- struct{}{}; return nil }
	t.Cleanup(func() { browserOpen = previous })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		select {
		case <-opened:
			cancel()
		case <-ctx.Done():
		}
	}()
	done, err := tryDeployFastPath(ctx, conn, cfg, "device", "inputs", runOptions{})
	// Cancelling ctx here stands in for Ctrl-C/SIGTERM interrupting the follow:
	// followExistingContainer reports that as ErrUserCancelled rather than a
	// silent nil, and leaves the app it did not start running (this fake has no
	// StopContainer).
	if !done || !errors.Is(err, ErrUserCancelled) || fake.startCalls != 0 {
		t.Fatalf("done=%v err=%v starts=%d", done, err, fake.startCalls)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal("host lifecycle did not run")
	}
	telemetry.mu.Lock()
	defer telemetry.mu.Unlock()
	if len(telemetry.requests) != 1 || telemetry.requests[0].GetAppName() != cfg.AppID {
		t.Fatalf("log requests=%v", telemetry.requests)
	}
}

func TestTryDeployFastPath_AttachedRejectsUnverifiedDeployment(t *testing.T) {
	for _, scenario := range []string{"changed inputs", "missing layer", "missing app", "missing fingerprint"} {
		t.Run(scenario, func(t *testing.T) {
			isolateFingerprintCache(t)
			cfg := &appconfig.AppConfig{AppID: "verified-app"}
			fake := &fastPathContainerClient{appName: cfg.AppID, state: agentpb.AppRunningState_RUNNING, presentLayers: map[string]bool{"layer": true}}
			if scenario != "missing fingerprint" {
				imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
			}
			inputHash := "inputs"
			switch scenario {
			case "changed inputs":
				inputHash = "changed"
			case "missing layer":
				fake.presentLayers = nil
			case "missing app":
				fake.appName = "different-app"
			}
			done, err := tryDeployFastPath(context.Background(), &grpcclient.AgentConnection{ContainerService: fake}, cfg, "device", inputHash, runOptions{})
			if done || err != nil || fake.startCalls != 0 {
				t.Fatalf("done=%v err=%v starts=%d; want normal build path", done, err, fake.startCalls)
			}
		})
	}
}

// A stopped container of another version is another deployment's, whatever
// this machine's fingerprint says: the fast path must not start it (the run
// would then read its version as a replacement of its own app) but deploy the
// project instead. The agent records "latest" for a wendy.json without a
// version; a device that reports no version is not compared.
func TestTryDeployFastPath_StoppedContainerOfAnotherVersionIsRedeployed(t *testing.T) {
	for _, tc := range []struct {
		name, cfgVersion, deviceVersion string
		detach, wantFastPath            bool
	}{
		{name: "another version, attached", cfgVersion: "1.0", deviceVersion: "2.0"},
		{name: "another version, detached", cfgVersion: "1.0", deviceVersion: "2.0", detach: true},
		{name: "a version where wendy.json sets none", deviceVersion: "1.0", detach: true},
		{name: "latest where wendy.json sets none", deviceVersion: "latest", detach: true, wantFastPath: true},
		{name: "the same version", cfgVersion: "1.0", deviceVersion: "1.0", detach: true, wantFastPath: true},
		{name: "no version reported", cfgVersion: "1.0", detach: true, wantFastPath: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateFingerprintCache(t)
			cfg := &appconfig.AppConfig{AppID: "app", Version: tc.cfgVersion}
			imagebuild.SaveDeployFingerprint(cfg.AppID, "device", imagebuild.DeployFingerprint{InputHash: "inputs", LayerDiffIDs: []string{"layer"}})
			fake := &foregroundFastPathClient{
				fastPathContainerClient: fastPathContainerClient{appName: cfg.AppID, appVersion: tc.deviceVersion, state: agentpb.AppRunningState_STOPPED, presentLayers: map[string]bool{"layer": true}},
				stream:                  &deploymentAckStream{remaining: 1, err: io.EOF},
			}
			var done bool
			var err error
			out := captureStderr(t, func() {
				done, err = tryDeployFastPath(context.Background(), &grpcclient.AgentConnection{ContainerService: fake}, cfg, "device", "inputs", runOptions{detach: tc.detach})
			})
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if tc.wantFastPath {
				if !done || fake.startCalls != 1 {
					t.Fatalf("done=%v starts=%d; want the existing container started", done, fake.startCalls)
				}
				return
			}
			if done || fake.startCalls != 0 || strings.Contains(out, "No changes detected") {
				t.Fatalf("done=%v starts=%d output %q; want the normal deploy path", done, fake.startCalls, out)
			}
		})
	}
}

func TestFollowExistingContainer_LogFailureDoesNotRestart(t *testing.T) {
	want := errors.New("connection lost")
	fake := &fastPathContainerClient{appName: "app", state: agentpb.AppRunningState_RUNNING}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{receiveErr: want}}
	err := followExistingContainer(context.Background(), &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
	if !errors.Is(err, want) || fake.startCalls != 0 {
		t.Fatalf("err=%v starts=%d", err, fake.startCalls)
	}
}

func TestFollowExistingContainer_ShowsContainerLogsAndExitsWhenStopped(t *testing.T) {
	shortenReplaceConfirm(t, sigkillTestWindow) // a stop with no exit recorded is re-checked
	fake := &fastPathContainerClient{appName: "app", state: agentpb.AppRunningState_STOPPED}
	record := testLogRecord("preserved stdout")
	record.Attributes = []*commonpb.KeyValue{testStringAttribute("stream", "stdout")}
	telemetry := &runLogsFakeClient{stream: &runLogsFakeStream{response: testRunLogsResponse(false, &logspb.ScopeLogs{Scope: &commonpb.InstrumentationScope{Name: "wendy.container"}, LogRecords: []*logspb.LogRecord{record}})}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	output := captureStdout(t, func() {
		err := followExistingContainer(ctx, &grpcclient.AgentConnection{ContainerService: fake, TelemetryService: telemetry}, &appconfig.AppConfig{AppID: "app"}, runOptions{}, appBaseline{})
		if err != nil {
			t.Fatal(err)
		}
	})
	if ctx.Err() != nil {
		t.Fatal("did not exit when the app stopped")
	}
	if !strings.Contains(output, "preserved stdout") {
		t.Fatalf("missing container logs: %q", output)
	}
}
