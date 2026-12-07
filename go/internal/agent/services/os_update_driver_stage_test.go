package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/oshealth"

	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// fakeSlotStager records staging calls and reports a fixed line.
type fakeSlotStager struct {
	mu       sync.Mutex
	order    *[]string
	urls     []string
	line     string
	block    chan struct{} // when set, staging waits for it to close
	ctxErrAt error         // ctx.Err() once unblocked
	atStage  func(ctx context.Context)
}

func (f *fakeSlotStager) StageForNewSlot(ctx context.Context, artifactURL string, report func(string)) {
	f.mu.Lock()
	f.urls = append(f.urls, artifactURL)
	if f.order != nil {
		*f.order = append(*f.order, "stage")
	}
	f.mu.Unlock()
	if f.atStage != nil {
		f.atStage(ctx)
	}
	if f.block != nil {
		<-f.block
		f.mu.Lock()
		f.ctxErrAt = ctx.Err()
		f.mu.Unlock()
	}
	report(f.line)
}

type stagingHarness struct {
	client   agentpb.WendyAgentServiceClient
	reboots  chan struct{}
	stateDir string
	// serverCtx is the UpdateOS stream's context as the server sees it.
	serverCtx chan context.Context
}

func startStagingHarness(t *testing.T, stager DriverSlotStager, order *[]string) *stagingHarness {
	t.Helper()
	h := &stagingHarness{reboots: make(chan struct{}, 1), stateDir: t.TempDir(), serverCtx: make(chan context.Context, 1)}
	orig := systemctlFn
	systemctlFn = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	install := func(ctx context.Context, onProgress func(string, int32)) error {
		*order = append(*order, "install")
		h.serverCtx <- ctx
		onProgress("done", 100)
		return nil
	}
	client, cleanup := startAgentServer(t, &mockNetworkManager{}, &mockHardwareDiscoverer{}, &mockBluetoothManager{}, func(svc *AgentService) {
		svc.isWendyOSHost = func() bool { return true }
		svc.osUpdateStateDir = h.stateDir
		svc.osUpdateAckWait = 100 * time.Millisecond
		svc.selectOSUpdater = func(string, string) (osUpdater, error) {
			return scriptedUpdater{fakeUpdater: fakeUpdater{nameVal: updaterNameWendyOS}, fn: install}, nil
		}
		svc.osUpdateReboot = func(string) error { h.reboots <- struct{}{}; return nil }
		svc.SetDriverStager(stager)
	})
	t.Cleanup(func() {
		cleanup()
		systemctlFn = orig
	})
	h.client = client
	return h
}

// assertPendingMarker fails unless the pending-update marker is on disk: a crash
// while staging must still leave the next boot its healthcheck verdict.
func assertPendingMarker(t *testing.T, stateDir string) {
	t.Helper()
	if _, found, err := oshealth.ReadPendingMarker(stateDir); err != nil || !found {
		t.Errorf("staging started before the pending update was recorded (found=%v, err=%v)", found, err)
	}
}

func TestUpdateOS_StagesDriverAddonsAfterInstallBeforeCompleted(t *testing.T) {
	var order []string
	stager := &fakeSlotStager{order: &order, line: "staged driver add-on wendyos-hello for kernel 7.0"}
	h := startStagingHarness(t, stager, &order)
	stager.atStage = func(context.Context) { assertPendingMarker(t, h.stateDir) }
	const url = "https://example.invalid/os.wendy"

	stream, err := h.client.UpdateOS(testCtx(t), &agentpb.UpdateOSRequest{ArtifactUrl: url})
	if err != nil {
		t.Fatal(err)
	}
	sawLine := false
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if resp.GetProgress().GetPhase() == stager.line {
			sawLine = true
		}
		if resp.GetCompleted() != nil {
			break
		}
	}
	if !sawLine {
		t.Error("the staging report never reached the client before Completed")
	}
	if len(stager.urls) != 1 || stager.urls[0] != url {
		t.Errorf("staged for %q, want exactly %q", stager.urls, url)
	}
	if len(order) != 2 || order[0] != "install" || order[1] != "stage" {
		t.Errorf("order = %q, want install then stage", order)
	}
}

// The slot is written once install returns and the reboot follows anyway, so a
// client that goes away must not cut staging short.
func TestUpdateOS_StagingOutlivesTheClient(t *testing.T) {
	var order []string
	stager := &fakeSlotStager{order: &order, line: "staged", block: make(chan struct{})}
	h := startStagingHarness(t, stager, &order)

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := h.client.UpdateOS(ctx, &agentpb.UpdateOSRequest{ArtifactUrl: "https://example.invalid/os.wendy"})
	if err != nil {
		t.Fatal(err)
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("Recv: %v", err)
		}
		if resp.GetProgress().GetPhase() == "done" {
			break
		}
	}
	cancel()
	select { // the server has seen the client go before staging resumes
	case <-(<-h.serverCtx).Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the server never saw the client cancel")
	}
	close(stager.block)

	select {
	case <-h.reboots:
	case <-time.After(5 * time.Second):
		t.Fatal("no reboot after staging")
	}
	stager.mu.Lock()
	defer stager.mu.Unlock()
	if len(stager.urls) != 1 {
		t.Fatalf("staging ran %d times, want once", len(stager.urls))
	}
	if stager.ctxErrAt != nil {
		t.Errorf("staging context ended with the client: %v", stager.ctxErrAt)
	}
}

func TestUpdateOSV2_StagesDriverAddonsBeforeCompleted(t *testing.T) {
	orig := systemctlFn
	systemctlFn = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	t.Cleanup(func() { systemctlFn = orig })

	var order []string
	stager := &fakeSlotStager{order: &order, line: "staged driver add-on wendyos-hello for kernel 7.0"}
	svc := NewOSUpdateService(zap.NewNop(), &AgentInstaller{})
	svc.isWendyOSHost = func() bool { return true }
	svc.stateDir = t.TempDir()
	clientCtx, clientGone := context.WithCancel(context.Background())
	defer clientGone()
	svc.selectUpdater = func(string, string) (osUpdater, error) {
		return scriptedUpdater{fakeUpdater: fakeUpdater{nameVal: updaterNameWendyOS}, fn: func(_ context.Context, onProgress func(string, int32)) error {
			order = append(order, "install")
			onProgress("done", 100)
			clientGone() // the client leaves as the install finishes
			return nil
		}}, nil
	}
	svc.SetDriverStager(stager)
	stream := &osUpdateV2Stream{ctx: clientCtx}
	var stageCtxErr error
	stager.atStage = func(ctx context.Context) {
		assertPendingMarker(t, svc.stateDir)
		stageCtxErr = ctx.Err()
	}

	if err := svc.UpdateOS(&agentpbv2.UpdateOSRequest{ArtifactUrl: "https://example.invalid/os.wendy"}, stream); err != nil {
		t.Fatal(err)
	}
	lineAt, completedAt := -1, -1
	for i, r := range stream.sent {
		if r.GetProgress().GetPhase() == stager.line {
			lineAt = i
		}
		if r.GetCompleted() != nil {
			completedAt = i
		}
	}
	if lineAt < 0 || completedAt < 0 || lineAt > completedAt {
		t.Errorf("staging report at %d, Completed at %d; want the report first", lineAt, completedAt)
	}
	if len(order) != 2 || order[1] != "stage" {
		t.Errorf("order = %q, want install then stage", order)
	}
	if stageCtxErr != nil {
		t.Errorf("staging context ended with the client: %v", stageCtxErr)
	}
}
