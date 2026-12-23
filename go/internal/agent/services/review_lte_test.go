package services

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/agent/appcgroup"
	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"os"
	"testing"
	"time"
)

func TestReviewLTECgroup(t *testing.T) {
	for _, service := range []string{"", "wendy-lte-service", "ui"} {
		path := appcgroup.ContainerPath("dev.example.lte", service, true)
		app, svc, ok := appServiceFromCgroup("0::" + path + "\n")
		if !ok || app != "dev.example.lte" || svc != service {
			t.Fatal(path, app, svc, ok)
		}
	}
}
func TestReviewLTEKernel(t *testing.T) {
	for _, mode := range []string{"stop", "exit", "restart"} {
		t.Run(mode, func(t *testing.T) {
			lteSocketRoot(t)
			dir := t.TempDir()
			lteBound(t, dir)
			lte := NewLTE(dir, zap.NewNop())
			lte.SetPrincipal(ltePrincipal)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			manager := NewAppSystemAPISocketManager(ctx, zap.NewNop(), &recordingNotificationSender{})
			manager.SetLTE(lte)
			manager.SetLTEAssignment(lteTestAssignment)
			peers := newLTEPeers()
			peers.install(manager)
			manager.peerCred = readPeerCredentials
			pid := int32(os.Getpid())
			peers.process(pid, lteApp, "", 1, true)
			peers.cgroup[pid] = "0::" + appcgroup.ContainerPath(lteApp, "", true) + "\n"
			sockDir, err := manager.Ensure(lteApp, "", []string{SystemAPICapabilityLTEModem})
			if err != nil {
				t.Fatal(err)
			}
			client := ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, pid))
			w, err := client.WatchBinding(ctx, &ltemodempb.WatchBindingRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if b, err := w.Recv(); err != nil || b.GetFactorySecretName() != lteFactoryName {
				t.Fatal("failed valid launch")
			}
			t.Log("verified active launch")
			peers.mu.Lock()
			delete(peers.launch, lteApp+"/")
			peers.mu.Unlock()
			if mode == "stop" {
				manager.RecheckLaunches(lteApp)
			}
			if mode == "restart" {
				peers.process(pid+1, lteApp, "", 1, true)
			}
			if _, err := client.ReportState(ctx, &ltemodempb.ReportStateRequest{}); status.Code(err) != codes.PermissionDenied {
				t.Fatal("expected permission denied", err)
			}
			if _, err := lte.LearnModem(ctx, &ltemodempb.LearnModemRequest{IntentId: lteIntent, Modem: []byte("A"), Inventory: &ltemodempb.LteModemInventory{Manufacturer: "Synthetic"}}); err != nil {
				t.Fatal(err)
			}
			b, err := w.Recv()
			if err == nil && b.GetFactorySecretName() == lteFactoryName {
				t.Fatal("old WatchBinding delivered synthetic password after launch ended")
			}
			if status.Code(err) != codes.PermissionDenied {
				t.Fatal("expected permission denied", err)
			}
		})
	}
}

func TestReviewLTEOpeningAtStop(t *testing.T) {
	lteSocketRoot(t)
	dir := t.TempDir()
	lteBound(t, dir)
	lte := NewLTE(dir, zap.NewNop())
	lte.SetPrincipal(ltePrincipal)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	manager := NewAppSystemAPISocketManager(ctx, zap.NewNop(), &recordingNotificationSender{})
	manager.SetLTE(lte)
	manager.SetLTEAssignment(lteTestAssignment)
	peers := newLTEPeers()
	peers.install(manager)
	manager.peerCred = readPeerCredentials
	pid := int32(os.Getpid())
	peers.process(pid, lteApp, "", 1, true)
	peers.cgroup[pid] = "0::" + appcgroup.ContainerPath(lteApp, "", true) + "\n"
	sockDir, err := manager.Ensure(lteApp, "", []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	client := ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, pid))

	launch := manager.launchPID
	captured := make(chan struct{})
	resume := make(chan struct{})
	manager.SetLaunchPID(func(appID, serviceName string) (int32, error) {
		live, err := launch(appID, serviceName)
		if live == pid && err == nil {
			close(captured)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
		return live, err
	})
	w, err := client.WatchBinding(ctx, &ltemodempb.WatchBindingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-captured:
	case <-ctx.Done():
		t.Fatal("no launch check")
	}
	peers.mu.Lock()
	delete(peers.launch, lteApp+"/")
	peers.mu.Unlock()
	manager.RecheckLaunches(lteApp)
	close(resume)
	b, err := w.Recv()
	if err == nil && b.GetFactorySecretName() == lteFactoryName {
		t.Fatal("WatchBinding overlapping stop delivered synthetic password after stop returned")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatal("expected permission denied", err)
	}
}
