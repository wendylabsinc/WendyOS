package services

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
)

// The LTE handoff is served only to an app entitled to lte-modem, on its own
// System API socket; a live WatchBinding ends when the app loses it.
func TestLTEHandoffOnAppSystemAPISocket(t *testing.T) {
	oldRoot := AppSystemAPISocketRootPath
	root, err := os.MkdirTemp("/tmp", "wendy-system-api-")
	if err != nil {
		t.Fatal(err)
	}
	AppSystemAPISocketRootPath = root
	t.Cleanup(func() { AppSystemAPISocketRootPath = oldRoot; _ = os.RemoveAll(root) })

	dir := t.TempDir()
	lteBound(t, dir)
	lte := NewLTE(dir, zap.NewNop())
	lte.SetPrincipal(ltePrincipal)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := NewAppSystemAPISocketManager(ctx, zap.NewNop(), &recordingNotificationSender{})
	manager.SetLTE(lte)
	manager.SetLTEAssignment(lteTestAssignment)
	peers := newLTEPeers()
	peers.install(manager)
	peers.fallback = 100
	peers.process(100, "wendy-lte-service", "modem", 50, true)
	lteDir, err := manager.Ensure("wendy-lte-service", "modem", []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Ensure("wendy-lte-service", "ui", []string{SystemAPICapabilityNotifications}); err != nil {
		t.Fatal(err)
	}
	otherDir, err := manager.Ensure("com.example.other", "", []string{SystemAPICapabilityNotifications})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(dir string) ltemodempb.LteModemHandoffServiceClient {
		conn, err := grpc.NewClient("unix://"+filepath.Join(dir, SystemAPISocketFilename), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return ltemodempb.NewLteModemHandoffServiceClient(conn)
	}
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()

	// An app without lte-modem gets nothing, stream or unary.
	other := dial(otherDir)
	if w, err := other.WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{}); err == nil {
		if _, err = w.Recv(); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("other app WatchBinding: %v", err)
		}
	}
	if _, err := other.BeginRotation(callCtx, &ltemodempb.BeginRotationRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("other app BeginRotation: %v", err)
	}

	client := dial(lteDir)
	watch, err := client.WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := watch.Recv()
	if err != nil || b.GetState() != ltemodempb.LteBinding_STATE_CURRENT || b.GetFactorySecretName() != lteFactoryName {
		t.Fatalf("binding %v, %v", b, err)
	}
	if _, err := client.LearnModem(callCtx, &ltemodempb.LearnModemRequest{IntentId: lteIntent, Modem: []byte("A"),
		Inventory: &ltemodempb.LteModemInventory{Manufacturer: "Synthetic"}}); err != nil {
		t.Fatal(err)
	}
	if b, err = watch.Recv(); err != nil || string(b.GetLearnedModem()) != "A" || b.GetModemGeneration() != 1 {
		t.Fatalf("after learning: %v, %v", b, err)
	}
	if _, err := client.LearnModem(callCtx, &ltemodempb.LearnModemRequest{IntentId: lteIntent, ModemGeneration: 1, Modem: []byte("B"), Replace: true,
		Inventory: &ltemodempb.LteModemInventory{Serial: string(make([]byte, 129))}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized inventory: %v", err)
	}

	// The enrollment ends: the stream sends no binding, no password, of it.
	lte.SetPrincipal("")
	if b, err = watch.Recv(); err != nil || b.GetState() != ltemodempb.LteBinding_STATE_NONE || b.GetFactoryPassword() != "" {
		t.Fatalf("after the identity switch: %v, %v", b, err)
	}

	// Redeployed without lte-modem: the live stream ends, calls are refused.
	if _, err := manager.Ensure("wendy-lte-service", "modem", []string{SystemAPICapabilityNotifications}); err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("watch after revocation: %v", err)
	}
	if _, err := client.ReportState(callCtx, &ltemodempb.ReportStateRequest{IntentId: lteIntent, ModemGeneration: 1,
		State: ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unary after revocation: %v", err)
	}
}

// An app that stops reading WatchBinding cannot hold up an enrollment
// change: its connection is closed, and it never gets the old binding again.
func TestLTEHandoffIdleWatcherDoesNotBlockSwitch(t *testing.T) {
	oldRoot := AppSystemAPISocketRootPath
	root, err := os.MkdirTemp("/tmp", "wendy-system-api-")
	if err != nil {
		t.Fatal(err)
	}
	AppSystemAPISocketRootPath = root
	t.Cleanup(func() { AppSystemAPISocketRootPath = oldRoot; _ = os.RemoveAll(root) })

	dir := t.TempDir()
	lteBound(t, dir)
	lte := NewLTE(dir, zap.NewNop())
	lte.SetPrincipal(ltePrincipal)
	s := lte.Store()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := NewAppSystemAPISocketManager(ctx, zap.NewNop(), &recordingNotificationSender{})
	manager.SetLTE(lte)
	manager.SetLTEAssignment(lteTestAssignment)
	peers := newLTEPeers()
	peers.install(manager)
	peers.fallback = 100
	peers.process(100, "wendy-lte-service", "", 50, true)
	sockDir, err := manager.Ensure("wendy-lte-service", "", []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := grpc.NewClient("unix://"+filepath.Join(sockDir, SystemAPISocketFilename), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	watch, err := ltemodempb.NewLteModemHandoffServiceClient(conn).WatchBinding(ctx, &ltemodempb.WatchBindingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatal(err)
	}
	// A 12 KB identity, then changes nobody reads: the window fills.
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, bytes.Repeat([]byte("X"), 12000), false, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		state := LTEModemNotFound
		if i%2 == 1 {
			state = LTEModemFactory
		}
		if err := s.ReportState(t.Context(), lteIntent, 1, state, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Millisecond)
	}
	// The stalled stream holds no lock others need: the store, the
	// postbox's pull and a removal all go on.
	within := func(what string, f func()) {
		t.Helper()
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s blocked by an idle watcher", what)
		}
	}
	p := NewPostbox(zap.NewNop(), nil, dir, nil)
	p.SetLTE(lte)
	within("the store", func() {
		if lte.Store() != s {
			t.Error("store changed")
		}
	})
	within("the postbox pull", func() {
		if !slices.Contains(p.acceptedOperations(), lteRemoveOperation) {
			t.Error("LTE removal not accepted")
		}
	})
	within("a removal", func() {
		if err := lte.Store().Remove(lteIntent); err != nil {
			t.Error(err)
		}
	})
	// Two resets at once, both bounded.
	within("concurrent resets", func() {
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() { defer wg.Done(); lte.SetPrincipal("") }()
		}
		wg.Wait()
	})
	if lte.Store() != nil {
		t.Fatal("store not retired")
	}
	// Whatever it buffered was sent before the switch; nothing after it.
	for {
		b, err := watch.Recv()
		if err != nil {
			break
		}
		if b.GetState() != ltemodempb.LteBinding_STATE_NONE && b.GetFactorySecretName() != lteFactoryName {
			t.Fatalf("unexpected binding %v", b)
		}
	}
}

func TestLTEHandoffReconnect(t *testing.T) {
	dir := t.TempDir()
	lte, r := lteTestReporter(t, dir, &lteFakeCloud{})
	s := lteEnroll(t, dir, lteDeviceA, lte, r)
	modem := []byte("A")
	if _, err := s.LearnModem(t.Context(), lteIntent, 0, modem, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginRotation(t.Context(), lteIntent, 1, "r1", []byte("P1"), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRotation(t.Context(), lteIntent, 1, "r1", true, modem); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportState(t.Context(), lteIntent, 1, LTEModemNotFound, nil); err != nil {
		t.Fatal(err)
	}
	lteQueue(t, s, "missing")
	confirm := func(intent string, login []byte, want codes.Code) {
		t.Helper()
		_, err := lte.ReportState(t.Context(), &ltemodempb.ReportStateRequest{
			IntentId: intent, ModemGeneration: 1, State: ltemodempb.LteReportedState_LTE_REPORTED_STATE_ROTATED, LoggedInModem: login,
		})
		if status.Code(err) != want {
			t.Fatalf("ReportState: %v, want %v", err, want)
		}
	}
	confirm("old-binding", modem, codes.FailedPrecondition)
	confirm(lteIntent, nil, codes.FailedPrecondition)
	confirm(lteIntent, []byte("B"), codes.FailedPrecondition)
	confirm(lteIntent, modem, codes.OK)
	if s.State().ModemState != LTEModemRotated {
		t.Fatal("missing reconnect report")
	}
	b := lteQueue(t, s, "reconnected")
	watch := s.Changed()
	confirm(lteIntent, modem, codes.OK)
	confirm(lteIntent, []byte("B"), codes.FailedPrecondition)
	if _, seq, payload := s.QueuedReport(); seq != b.Sequence || string(payload) != "reconnected" || s.Changed() != watch || s.State().Owed {
		t.Fatal("duplicate reconnect changed the queued report or notified a watcher")
	}
}
