package services

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	sharedenv "github.com/wendylabsinc/wendy/go/internal/shared/env"
	"github.com/wendylabsinc/wendy/go/proto/gen/ltemodempb"
	systempb "github.com/wendylabsinc/wendy/go/proto/gen/systempb"
)

// ltePeers stands in for the kernel and containerd: each client binds its own
// unix address, which names a pid; pids have cgroups and parents, and app
// services have a launch (init) pid. Synthetic values only.
type ltePeers struct {
	mu       sync.Mutex
	pidOf    map[string]int32 // client address -> pid
	fallback int32            // pid of a client with no address of its own
	cgroup   map[int32]string
	parent   map[int32]int32
	launch   map[string]int32 // app/service -> init pid
}

func newLTEPeers() *ltePeers {
	return &ltePeers{pidOf: map[string]int32{}, cgroup: map[int32]string{}, parent: map[int32]int32{}, launch: map[string]int32{}}
}

func scopeOf(appID, serviceName string) string {
	unit := sharedenv.SystemdServiceName() + "-" + appID
	if serviceName != "" {
		unit += "@" + serviceName
	}
	return "0::/system.slice/" + unit + ".scope\n"
}

// process records pid as a process of appID/serviceName whose parent is
// parent; launched marks it as the container's init.
func (p *ltePeers) process(pid int32, appID, serviceName string, parent int32, launched bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cgroup[pid] = scopeOf(appID, serviceName)
	p.parent[pid] = parent
	if launched {
		p.launch[appID+"/"+serviceName] = pid
	}
}

func (p *ltePeers) install(m *AppSystemAPISocketManager) {
	m.peerCred = func(c net.Conn) (peerCredentials, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if pid, ok := p.pidOf[c.RemoteAddr().String()]; ok {
			return peerCredentials{PID: pid}, nil
		}
		if p.fallback != 0 {
			return peerCredentials{PID: p.fallback}, nil
		}
		return peerCredentials{}, errors.New("no synthetic peer")
	}
	m.cgroupOfPID = func(pid int32) (string, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if cg, ok := p.cgroup[pid]; ok {
			return cg, nil
		}
		return "", os.ErrNotExist
	}
	m.parentOfPID = func(pid int32) (int32, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if ppid, ok := p.parent[pid]; ok {
			return ppid, nil
		}
		return 0, os.ErrNotExist
	}
	m.SetLaunchPID(func(appID, serviceName string) (int32, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if pid, ok := p.launch[appID+"/"+serviceName]; ok {
			return pid, nil
		}
		return 0, errors.New("no running task")
	})
}

// dialAs connects to the socket in dir from its own address, attributed to pid.
func (p *ltePeers) dialAs(t *testing.T, dir string, pid int32) *grpc.ClientConn {
	t.Helper()
	clientDir, err := os.MkdirTemp("/tmp", "lte-peer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(clientDir) })
	local := filepath.Join(clientDir, fmt.Sprintf("c%d", pid))
	p.mu.Lock()
	p.pidOf[local] = pid
	p.mu.Unlock()
	target := filepath.Join(dir, SystemAPISocketFilename)
	conn, err := grpc.NewClient("passthrough:///lte", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			_ = os.Remove(local)
			d := net.Dialer{LocalAddr: &net.UnixAddr{Name: local, Net: "unix"}}
			return d.DialContext(ctx, "unix", target)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func lteSocketRoot(t *testing.T) {
	t.Helper()
	oldRoot := AppSystemAPISocketRootPath
	root, err := os.MkdirTemp("/tmp", "wendy-system-api-")
	if err != nil {
		t.Fatal(err)
	}
	AppSystemAPISocketRootPath = root
	t.Cleanup(func() { AppSystemAPISocketRootPath = oldRoot; _ = os.RemoveAll(root) })
}

const (
	lteApp     = "wendy-lte-service"
	lteService = "wendy-lte-service"
)

// Only the verified launch of wendy-lte-service reaches the LTE handoff:
// not a sibling service on the same socket (whose notifications still work),
// not a process exec'd into the LTE container, not an unattributable caller,
// not another app's container. Replacing or stopping the service revokes
// its access, live streams included.
func TestLTEAccessIsTheVerifiedLaunchOnly(t *testing.T) {
	lteSocketRoot(t)
	dir := t.TempDir()
	lteBound(t, dir)
	lte := NewLTE(dir, zap.NewNop())
	lte.SetPrincipal(ltePrincipal)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sender := &recordingNotificationSender{}
	manager := NewAppSystemAPISocketManager(ctx, zap.NewNop(), sender)
	manager.SetLTE(lte)
	manager.SetLTEAssignment(lteTestAssignment)
	peers := newLTEPeers()
	peers.install(manager)

	// Only the modem service holds the lte-modem entitlement.
	sockDir, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Ensure(lteApp, "ui", []string{SystemAPICapabilityNotifications}); err != nil {
		t.Fatal(err)
	}
	const shim = 50
	peers.process(100, lteApp, lteService, shim, true)  // the launch
	peers.process(101, lteApp, lteService, 100, false)  // its child
	peers.process(102, lteApp, lteService, shim, false) // exec'd in later
	peers.process(200, lteApp, "ui", shim, true)        // sibling
	peers.process(300, "dev.example.claimant", lteService, shim, true)
	peers.process(shim, "", "", 1, false)
	peers.cgroup[shim] = "0::/system.slice/containerd.service\n"

	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	handoff := func(pid int32) ltemodempb.LteModemHandoffServiceClient {
		return ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, pid))
	}
	refused := func(name string, c ltemodempb.LteModemHandoffServiceClient) {
		t.Helper()
		if _, err := c.ReportState(callCtx, &ltemodempb.ReportStateRequest{IntentId: lteIntent, State: ltemodempb.LteReportedState_LTE_REPORTED_STATE_FACTORY}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s unary: %v", name, err)
		}
		w, err := c.WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{})
		if err == nil {
			_, err = w.Recv()
		}
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s WatchBinding: %v", name, err)
		}
	}
	allowed := func(name string, c ltemodempb.LteModemHandoffServiceClient) ltemodempb.LteModemHandoffService_WatchBindingClient {
		t.Helper()
		w, err := c.WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b, err := w.Recv(); err != nil || b.GetFactorySecretName() != lteFactoryName {
			t.Fatalf("%s: %v, %v", name, b, err)
		}
		return w
	}

	launch := allowed("the launch", handoff(100))
	allowed("the launch's child", handoff(101))
	refused("a process exec'd into the container", handoff(102))
	refused("a sibling service", handoff(200))
	refused("another app's container", handoff(300))
	refused("an unattributable caller", handoff(999))

	// The sibling keeps its notifications on the shared socket.
	if _, err := systempb.NewNotificationServiceClient(peers.dialAs(t, sockDir, 200)).Send(callCtx, validSystemNotificationRequest()); err != nil {
		t.Fatalf("sibling notification: %v", err)
	}

	// Replaced: the old service is released, the new one launched. The live
	// stream ends though the new image verified too, and the old launch's
	// processes no longer count.
	manager.Release(lteApp, lteService)
	if _, err := launch.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stream across replacement: %v", err)
	}
	if _, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityLTEModem}); err != nil {
		t.Fatal(err)
	}
	peers.process(110, lteApp, lteService, shim, true)
	refused("the replaced launch", handoff(100))
	launch = allowed("the new launch", handoff(110))

	// Replaced by an unverified image: the containerd side grants no LTE.
	if _, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityNotifications}); err != nil {
		t.Fatal(err)
	}
	if _, err := launch.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stream after unverified replacement: %v", err)
	}
	refused("an unverified replacement", handoff(110))

	// Stopped: no running task, nothing is the launch.
	if _, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityLTEModem}); err != nil {
		t.Fatal(err)
	}
	peers.mu.Lock()
	delete(peers.launch, lteApp+"/"+lteService)
	peers.mu.Unlock()
	refused("a stopped service", handoff(110))
}

// With no way to check launches, every LTE caller is refused.
func TestLTEAccessFailsClosedWithoutLaunchCheck(t *testing.T) {
	lteSocketRoot(t)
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
	manager.launchPID = nil
	sockDir, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	peers.process(100, lteApp, lteService, 50, true)
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	_, err = ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, 100)).ReportState(callCtx, &ltemodempb.ReportStateRequest{IntentId: lteIntent})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v", err)
	}
}

// Stopping the service ends its LTE streams at once, though the client keeps
// its connection; the owner stays, so a sibling's notifications go on and the
// restarted service reaches LTE again. A recheck while the launch still runs
// ends nothing.
func TestLTEStopEndsTheServicesStreams(t *testing.T) {
	lteSocketRoot(t)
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
	sockDir, err := manager.Ensure(lteApp, lteService, []string{SystemAPICapabilityLTEModem})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Ensure(lteApp, "ui", []string{SystemAPICapabilityNotifications}); err != nil {
		t.Fatal(err)
	}
	peers.process(100, lteApp, lteService, 50, true)
	peers.process(200, lteApp, "ui", 50, true)
	callCtx, callCancel := context.WithTimeout(ctx, 5*time.Second)
	defer callCancel()
	watch, err := ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, 100)).WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatal(err)
	}

	// Still running: the stream survives a recheck and gets the next change.
	manager.RecheckLaunches(lteApp)
	if _, err := lte.Store().LearnModem(t.Context(), lteIntent, 0, []byte("A"), false, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := watch.Recv(); err != nil || string(b.GetLearnedModem()) != "A" {
		t.Fatalf("after a recheck of a running launch: %v, %v", b, err)
	}

	// Stopped.
	peers.mu.Lock()
	delete(peers.launch, lteApp+"/"+lteService)
	peers.mu.Unlock()
	manager.RecheckLaunches(lteApp)
	if _, err := watch.Recv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stream after stop: %v", err)
	}
	if _, err := systempb.NewNotificationServiceClient(peers.dialAs(t, sockDir, 200)).Send(callCtx, validSystemNotificationRequest()); err != nil {
		t.Fatalf("sibling notification after stop: %v", err)
	}

	// Restarted: a new launch of the same service.
	peers.process(120, lteApp, lteService, 50, true)
	w, err := ltemodempb.NewLteModemHandoffServiceClient(peers.dialAs(t, sockDir, 120)).WatchBinding(callCtx, &ltemodempb.WatchBindingRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Recv(); err != nil {
		t.Fatalf("restarted launch: %v", err)
	}
}

func lteTestAssignment(_ context.Context, app, _ string) (*cloudpbv2.DeviceAssignment, error) {
	return &cloudpbv2.DeviceAssignment{
		Device: ltePrincipal, AppId: app,
		Secrets: []*cloudpbv2.DeviceSecret{{Value: &cloudpbv2.SealedSecret{AppId: app, Name: lteFactoryName, Version: 1}}},
	}, nil
}

func TestLTEAssignmentMustMatchBothDeviceAndFactoryVersion(t *testing.T) {
	a, err := lteTestAssignment(context.Background(), lteGrant.GetAppId(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), lteAssignmentKey{}, a)
	st := LTEState{Grant: lteGrant, Factory: lteFactoryRef}
	if !lteAssigned(ctx, ltePrincipal, st) {
		t.Fatal("refused the assigned factory input")
	}
	if lteAssigned(ctx, lteDeviceB, st) {
		t.Fatal("allowed another device to use the factory input")
	}
	a.Secrets[0].Value.Version++
	if lteAssigned(ctx, ltePrincipal, st) {
		t.Fatal("allowed the wrong factory version")
	}
}

func TestLTEWriteRechecksAssignmentAfterFactoryChange(t *testing.T) {
	dir := t.TempDir()
	lteBound(t, dir)
	l := NewLTE(dir, zap.NewNop())
	l.SetPrincipal(ltePrincipal)
	a, err := lteTestAssignment(t.Context(), lteGrant.GetAppId(), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), lteAssignmentKey{}, a)
	err = l.write(ctx, func(s *LTEStore) error {
		// Apply a new factory version between the socket check and the mutation.
		next := &cloudpbv2.SecretRef{Name: lteFactoryName, Version: 2}
		if _, err := s.ApplyIntent(lteIntent, 2, next, lteGrant, []byte("readers-1"), false); err != nil {
			t.Fatal(err)
		}
		_, err := s.LearnModem(ctx, lteIntent, 0, []byte("A"), false, nil)
		return err
	})
	if status.Code(err) != codes.FailedPrecondition || l.Store().State().ModemGen != 0 {
		t.Fatalf("stale launch learned a modem or returned wrong error: %v", err)
	}
}
