package services

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/localsocket"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshsharing"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	adminTenantID = "0b7c1d9e-2a3f-4c5d-8e90-1234567890ab"
	adminDeviceID = "11111111-2222-4333-8444-555555555555"
	adminPeerID   = "22222222-3333-4444-8555-666666666666"
	otherTenantID = "f4a1b2c3-d4e5-4f60-9a7b-8c9d0e1f2a3b"
)

func adminTenant(t *testing.T) meshid.Tenant {
	t.Helper()
	tenant, err := meshid.ParseTenant(adminTenantID)
	if err != nil {
		t.Fatalf("tenant UUID: %v", err)
	}
	return tenant
}

func adminDevice(t *testing.T) meshid.Device {
	t.Helper()
	device, err := meshid.ParseDevice(adminTenant(t), adminDeviceID)
	if err != nil {
		t.Fatalf("device UUID: %v", err)
	}
	return device
}

// userPrincipal names a tenant-scoped user caller, the only principal the
// admin service accepts for local mesh administration.
func userPrincipal(tenantID, name string) string {
	return certs.UserSPIFFEURI(tenantID, name)
}

// localAdminSocketCtx is a caller on the agent's local control socket as grpc
// reports it on Linux: a unix peer with no TLS.
func localAdminSocketCtx() context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.UnixAddr{Name: "@", Net: "unix"}})
}

// plaintextTCPCtx is a caller on the pre-provisioning plaintext listener. It
// has no TLS either, and anyone on the LAN can be it.
func plaintextTCPCtx() context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 50051}})
}

// Only the read-only RPCs widen, and only for the local admin socket. Writes
// still demand a user in this device's tenant, and the plaintext listener is
// refused everything even though it also carries no certificate.
func TestLocalMeshAdminCallerMatrix(t *testing.T) {
	_, snapshot, _ := topologyFixture(t)
	tenant, device := adminTenant(t), adminDevice(t)
	for _, tc := range []struct {
		name        string
		ctx         context.Context
		read, write codes.Code
	}{
		{"local admin socket", localAdminSocketCtx(), codes.OK, codes.PermissionDenied},
		{"plaintext TCP", plaintextTCPCtx(), codes.PermissionDenied, codes.PermissionDenied},
		{"no peer", context.Background(), codes.PermissionDenied, codes.PermissionDenied},
		{"device certificate", ctxWithIdentity(t, device.Principal()), codes.PermissionDenied, codes.PermissionDenied},
		{"user in another tenant", ctxWithIdentity(t, userPrincipal(otherTenantID, "bob")), codes.PermissionDenied, codes.PermissionDenied},
		{"user in this tenant", ctxWithIdentity(t, userPrincipal(adminTenantID, "alice")), codes.OK, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
			reads := 0
			svc.SetTopologySource(func() localmesh.NodeSnapshot { reads++; return snapshot })
			if _, err := svc.GetLocalMeshStatus(tc.ctx, &pb.GetLocalMeshStatusRequest{}); status.Code(err) != tc.read {
				t.Fatalf("status: got %v, want %v", err, tc.read)
			}
			topology, err := svc.GetLocalMeshTopology(tc.ctx, &pb.GetLocalMeshTopologyRequest{})
			if status.Code(err) != tc.read {
				t.Fatalf("topology: got %v, want %v", err, tc.read)
			}
			if tc.read == codes.OK && (!topology.GetRuntimeAvailable() || topology.GetSelfDeviceId() != device.UUID().String() || len(topology.GetPeers()) != 2) {
				t.Fatalf("topology: %v", topology)
			}
			if tc.read != codes.OK && reads != 0 {
				t.Fatal("refused caller read topology")
			}
			_, err = svc.ConfigureLocalMesh(tc.ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(true), Nan: proto.Bool(true)})
			if status.Code(err) != tc.write {
				t.Fatalf("configure: got %v, want %v", err, tc.write)
			}
			if tc.write != codes.OK {
				for _, name := range []string{"nan-mesh.json", localmesh.CarrierConfigName} {
					if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatalf("refused configure saved %s: %v", name, err)
					}
				}
			}
		})
	}
}

// The local socket widens who may read, not when: an unenrolled device has no
// tenant to scope its view to, so every reader gets the same refusal.
func TestLocalMeshAdminReadRequiresEnrollment(t *testing.T) {
	_, snapshot, _ := topologyFixture(t)
	for name, identity := range map[string]func() (meshid.Tenant, meshid.Device){
		"no identity source": nil,
		"not enrolled":       func() (meshid.Tenant, meshid.Device) { return meshid.Tenant{}, meshid.Device{} },
	} {
		t.Run(name, func(t *testing.T) {
			svc := NewLocalMeshAdminService(nil, t.TempDir(), identity)
			reads := 0
			svc.SetTopologySource(func() localmesh.NodeSnapshot { reads++; return snapshot })
			for caller, ctx := range map[string]context.Context{
				"local admin socket":  localAdminSocketCtx(),
				"user in this tenant": ctxWithIdentity(t, userPrincipal(adminTenantID, "alice")),
			} {
				if _, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{}); status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("%s status: got %v, want FailedPrecondition", caller, err)
				}
				if _, err := svc.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{}); status.Code(err) != codes.FailedPrecondition {
					t.Fatalf("%s topology: got %v, want FailedPrecondition", caller, err)
				}
			}
			if reads != 0 {
				t.Fatal("unenrolled device read topology")
			}
		})
	}
}

// The tests above fake the peer. This one serves the service on a real
// localsocket listener, so it fails if grpc stops reporting such a caller as a
// unix peer: that network is all that separates it from the plaintext listener.
func TestLocalMeshAdminOverRealLocalSocket(t *testing.T) {
	// Not t.TempDir: unix socket paths are limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "wnet")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "agent.sock")
	lis, err := localsocket.Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	_, snapshot, _ := topologyFixture(t)
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return tenant, device })
	svc.SetTopologySource(func() localmesh.NodeSnapshot { return snapshot })
	srv := grpc.NewServer()
	pb.RegisterWendyLocalMeshAdminServiceServer(srv, svc)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := pb.NewWendyLocalMeshAdminServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	topology, err := client.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
	if err != nil || topology.GetSelfDeviceId() != device.UUID().String() {
		t.Fatalf("topology over the local socket: %v %v", topology, err)
	}
	if _, err := client.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(true)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("configure over the local socket: got %v, want PermissionDenied", err)
	}
}

func TestLocalMeshAdminAuthorizationAndPartialUpdates(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	request := &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(true), Nan: proto.Bool(true)}
	for _, ctx := range []context.Context{
		context.Background(),
		ctxWithIdentity(t, device.Principal()),
		ctxWithIdentity(t, userPrincipal(otherTenantID, "bob")),
	} {
		if _, err := svc.ConfigureLocalMesh(ctx, request); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("configure authorization: %v", err)
		}
		if _, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("status authorization: %v", err)
		}
	}
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty update accepted: %v", err)
	}
	statusBefore, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	defaults := statusBefore.GetConfigured()
	if err != nil || statusBefore.GetRuntimeAvailable() || statusBefore.GetState() != "pending-runtime" ||
		!defaults.GetParticipate() || !defaults.GetEthernet() || !defaults.GetInfrastructureWifi() ||
		!defaults.GetNan() || !defaults.GetBle() || defaults.GetRoam() || defaults.GetShareUplink() {
		t.Fatalf("incorrect defaults: %+v %v", statusBefore, err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(false), Roam: proto.Bool(true)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("roam without participation accepted: %v", err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, request); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, update := range []*pb.ConfigureLocalMeshRequest{{Roam: proto.Bool(true)}, {ShareUplink: proto.Bool(true)}, {Ble: proto.Bool(true)}, {Ethernet: proto.Bool(true)}, {InfrastructureWifi: proto.Bool(true)}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.ConfigureLocalMesh(ctx, update); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || !got.GetConfigured().GetParticipate() || !got.GetConfigured().GetRoam() ||
		!got.GetConfigured().GetShareUplink() || !got.GetConfigured().GetNan() || !got.GetConfigured().GetBle() ||
		!got.GetConfigured().GetEthernet() || !got.GetConfigured().GetInfrastructureWifi() {
		t.Fatalf("partial settings lost: %+v %v", got, err)
	}
	if _, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(false)}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("non-atomic disable accepted: %v", err)
	}
	if _, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	got, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetConfigured().GetNan() || !got.GetConfigured().GetBle() ||
		!got.GetConfigured().GetEthernet() || !got.GetConfigured().GetInfrastructureWifi() {
		t.Fatalf("BLE inferred from NAN toggle: %+v %v", got, err)
	}
	svc.SetRuntimeStatusSource(func() LocalMeshRuntimeStatus {
		return LocalMeshRuntimeStatus{Available: true, State: "roaming", Detail: "using verified donor", AuthenticatedPeers: 3, GatewayPrincipal: device.Principal()}
	})
	got, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || !got.GetRuntimeAvailable() || got.GetGatewayPrincipal() != device.Principal() || got.GetAuthenticatedPeers() != 3 {
		t.Fatalf("runtime status not attached: %+v %v", got, err)
	}
	tenant, err = meshid.ParseTenant(otherTenantID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("stale user tenant accepted: %v", err)
	}
}

func TestLocalMeshNANScheduleDefaultsAndPartialUpdates(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))

	initial, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	low, high := initial.GetConfigured().GetNanLowBand(), initial.GetConfigured().GetNanHighBand()
	if !low.GetEnabled() || low.GetChannel() != 6 || low.GetSlots() != 3 ||
		!high.GetEnabled() || high.GetChannel() != 44 || high.GetSlots() != 20 {
		t.Fatalf("unexpected initial schedule: %v, %v", low, high)
	}
	changed, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
		NanHighBand: &pb.WiFiAwareDataBand{Channel: proto.Uint32(48), Slots: proto.Uint32(28)},
	})
	if err != nil || changed.GetConfigured().GetNanHighBand().GetSlots() != 28 {
		t.Fatalf("saving a valid schedule: %v, %v", changed, err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
		NanLowBand: &pb.WiFiAwareDataBand{Slots: proto.Uint32(4)},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("accepted overlapping schedule: %v", err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
		Nan:        proto.Bool(false),
		NanLowBand: &pb.WiFiAwareDataBand{Channel: proto.Uint32(11)},
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || saved.GetConfigured().GetNan() ||
		saved.GetConfigured().GetNanLowBand().GetChannel() != 11 || saved.GetConfigured().GetNanLowBand().GetSlots() != 3 ||
		saved.GetConfigured().GetNanHighBand().GetChannel() != 48 || saved.GetConfigured().GetNanHighBand().GetSlots() != 28 {
		t.Fatalf("wrong persisted settings: %v, %v", saved, err)
	}
	base, err := os.ReadFile(svc.carrierPath)
	if err != nil || strings.Contains(string(base), "nanSchedule") {
		t.Fatalf("legacy carrier file contains schedule metadata: %s, %v", base, err)
	}
}

func TestLocalMeshAdminCarrierUpdatePreservesConfiguredTCP(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, localmesh.CarrierConfigName)
	tenant, device := adminTenant(t), adminDevice(t)
	before := localmesh.TCPConfig{Listen: "127.0.0.1:17700", Peers: []localmesh.TCPPeer{{Device: adminPeerID, Address: "127.0.0.1:17701"}}}
	if err := meshsharing.SaveCarrierConfig(path, device, before); err != nil {
		t.Fatal(err)
	}
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(true), Ble: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(false), Ble: proto.Bool(false), Ethernet: proto.Bool(false), InfrastructureWifi: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	after, err := localmesh.LoadTCPConfig(path, device)
	if err != nil || after == nil || after.Listen != before.Listen || len(after.Peers) != 1 || after.Peers[0] != before.Peers[0] || after.NAN || after.BLE {
		t.Fatalf("TCP configuration lost: %+v %v", after, err)
	}
}

func TestLocalMeshAdminCanDisableLastCarrierWithoutTCPConfig(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(true), InfrastructureWifi: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	disableOtherCarriers := &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(false), Ble: proto.Bool(false), Ethernet: proto.Bool(false), LiteUsb: proto.Bool(false)}
	if _, err := svc.ConfigureLocalMesh(ctx, disableOtherCarriers); err != nil {
		t.Fatal(err)
	}
	carriers, err := localmesh.LoadTCPConfig(filepath.Join(dir, localmesh.CarrierConfigName), device)
	if err != nil || carriers == nil || !carriers.InfrastructureWiFi || carriers.NAN || carriers.BLE || carriers.Ethernet {
		t.Fatalf("partial update must preserve the remaining Wi-Fi carrier: %+v %v", carriers, err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{InfrastructureWifi: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	carriers, err = localmesh.LoadTCPConfig(filepath.Join(dir, localmesh.CarrierConfigName), device)
	if err != nil || carriers.HasCarrier() {
		t.Fatalf("explicitly disabled carriers must stay off: %+v %v", carriers, err)
	}
	// Keep the versioned record so a subsequent rollback has a known baseline.
	path := filepath.Join(dir, localmesh.CarrierConfigName)
	if _, err := localmesh.ReadTCPConfigFile(path); err != nil {
		t.Fatal(err)
	}
	clean := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	got, err := clean.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	cfg := got.GetConfigured()
	if err != nil || !cfg.GetParticipate() || cfg.GetEthernet() || cfg.GetInfrastructureWifi() || cfg.GetNan() || cfg.GetBle() || cfg.LiteUsb == nil || cfg.GetLiteUsb() ||
		got.GetState() != "waiting" || !strings.Contains(got.GetDetail(), "All carriers are disabled.") {
		t.Fatalf("saved override fell back to default carriers: %+v %v", got, err)
	}
	if _, err = clean.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	carriers, err = localmesh.LoadTCPConfig(path, device)
	if err != nil || carriers == nil || !carriers.Ethernet || carriers.NAN || carriers.BLE || carriers.InfrastructureWiFi || carriers.LiteUSBEnabled() {
		t.Fatalf("new config did not replace the all-off selection: %+v %v", carriers, err)
	}
}

func TestLocalMeshLiteUSBPolicy(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	newService := func() *LocalMeshAdminService {
		return NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	}
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	svc := newService()
	state, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || !state.GetConfigured().GetLiteUsb() {
		t.Fatalf("fresh USB default: %v, %v", state, err)
	}
	state, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{LiteUsb: proto.Bool(false)})
	if err != nil || state.GetConfigured().LiteUsb == nil || state.GetConfigured().GetLiteUsb() {
		t.Fatalf("disable USB: %v, %v", state, err)
	}
	svc = newService()
	state, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ble: proto.Bool(false)})
	if err != nil || state.GetConfigured().LiteUsb == nil || state.GetConfigured().GetLiteUsb() || !state.GetConfigured().GetEthernet() {
		t.Fatalf("USB choice after restart and unrelated update: %v, %v", state, err)
	}
	state, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{LiteUsb: proto.Bool(true), Ethernet: proto.Bool(false), InfrastructureWifi: proto.Bool(false), Nan: proto.Bool(false)})
	if err != nil || !state.GetConfigured().GetLiteUsb() {
		t.Fatalf("enable USB as the sole carrier: %v, %v", state, err)
	}
	carriers, err := localmesh.LoadTCPConfig(filepath.Join(dir, localmesh.CarrierConfigName), device)
	if err != nil || !carriers.HasCarrier() || !carriers.LiteUSBEnabled() || carriers.BLE || carriers.NAN || carriers.Ethernet || carriers.InfrastructureWiFi {
		t.Fatalf("USB-only runtime config: %v, %v", carriers, err)
	}
}

func TestLocalMeshParticipationDisableRetainsCarrierChoices(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	_, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(true), Nan: proto.Bool(true), Ble: proto.Bool(true), Ethernet: proto.Bool(true), InfrastructureWifi: proto.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		got, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(enabled)})
		if err != nil {
			t.Fatal(err)
		}
		c := got.GetConfigured()
		if c.GetParticipate() != enabled || !c.GetNan() || !c.GetBle() || !c.GetEthernet() || !c.GetInfrastructureWifi() {
			t.Fatalf("lost carrier preferences: %+v", c)
		}
		if !enabled && got.GetState() != "disabled" {
			t.Fatalf("saved disabled state: %+v", got)
		}
	}
}

// The runtime polls the saved documents, so when ConfigureLocalMesh returns it
// can still report the previous configuration, including on retries. Configure
// must not present that state as the result: enabling a disabled device used to answer
// "disabled", and disabling an active one answered "mesh-active".
func TestLocalMeshAdminConfigureDoesNotReportPreChangeRuntimeState(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	runtime := LocalMeshRuntimeStatus{Available: true, State: "disabled", Detail: "Wendy Net participation is disabled."}
	svc.SetRuntimeStatusSource(func() LocalMeshRuntimeStatus { return runtime })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	enable := &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(true), Ble: proto.Bool(true), Ethernet: proto.Bool(true), InfrastructureWifi: proto.Bool(true)}

	got, err := svc.ConfigureLocalMesh(ctx, enable)
	if err != nil {
		t.Fatal(err)
	}
	if c := got.GetConfigured(); !c.GetParticipate() || !c.GetBle() || !c.GetEthernet() || !c.GetInfrastructureWifi() {
		t.Fatalf("enable not saved: %+v", c)
	}
	if got.GetState() != "pending-runtime" || got.GetRuntimeAvailable() || got.GetAuthenticatedPeers() != 0 {
		t.Fatalf("enable reported the pre-change runtime state: %+v", got)
	}
	// Status can race the runtime's next configuration poll. Saved opt-in must
	// remain pending instead of reverting to the previous disabled snapshot.
	pending, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || !proto.Equal(pending, got) {
		t.Fatalf("status reverted to disabled before the runtime applied enable: %+v %v", pending, err)
	}

	// Retrying before the runtime polls must return the same saved intent.
	retry, err := svc.ConfigureLocalMesh(ctx, enable)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, retry) {
		t.Fatalf("retry attached stale runtime: first=%+v retry=%+v", got, retry)
	}
	// Pending opt-in must not suppress a genuine failure to apply it, or an
	// unavailable runtime's explanation, while waiting for the next poll.
	for _, observed := range []LocalMeshRuntimeStatus{
		{Available: true, State: "failed", Detail: "BLE adapter setup failed"},
		{Available: true, State: "error", Detail: "Internet sharing cleanup failed"},
		{State: "unavailable", Detail: "Runtime is unavailable on this platform"},
	} {
		runtime = observed
		status, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
		if err != nil || status.GetState() != observed.State || !strings.Contains(status.GetDetail(), observed.Detail) || status.GetRuntimeAvailable() != observed.Available {
			t.Fatalf("pending opt-in hid a runtime failure/unavailability: %+v %v", status, err)
		}
	}

	// Configure always acknowledges saved intent; status reports observations
	// once the runtime has applied the configuration.
	runtime = LocalMeshRuntimeStatus{Available: true, State: "mesh-active", Detail: "Carriers: BLE: ready; LAN: ready.", AuthenticatedPeers: 2, GatewayPrincipal: device.Principal()}
	got, err = svc.ConfigureLocalMesh(ctx, enable)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, retry) {
		t.Fatalf("unchanged configuration attached runtime observations: %+v", got)
	}
	got, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != runtime.State || !strings.Contains(got.GetDetail(), runtime.Detail) || !got.GetRuntimeAvailable() ||
		got.GetAuthenticatedPeers() != 2 || got.GetGatewayPrincipal() != runtime.GatewayPrincipal {
		t.Fatalf("status lost runtime observations: %+v", got)
	}

	for attempt := 0; attempt < 2; attempt++ {
		got, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(true)})
		if err != nil {
			t.Fatal(err)
		}
		if !got.GetConfigured().GetNan() || got.GetState() != "pending-runtime" || strings.Contains(got.GetDetail(), runtime.Detail) ||
			got.GetRuntimeAvailable() || got.GetAuthenticatedPeers() != 0 || got.GetGatewayPrincipal() != "" {
			t.Fatalf("carrier configure attempt %d reported the previous carriers' health: %+v", attempt+1, got)
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		got, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(false)})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetConfigured().GetParticipate() || got.GetState() != "disabled" || strings.Contains(got.GetDetail(), runtime.Detail) ||
			got.GetRuntimeAvailable() || got.GetAuthenticatedPeers() != 0 || got.GetGatewayPrincipal() != "" {
			t.Fatalf("disable attempt %d reported the pre-change runtime state: %+v", attempt+1, got)
		}
	}
}

func TestLocalMeshAdminReportsPendingLANCarriers(t *testing.T) {
	for name, carriers := range map[string]localmesh.TCPConfig{
		"Ethernet": {Ethernet: true},
		"Wi-Fi":    {InfrastructureWiFi: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := meshsharing.SaveConfig(filepath.Join(dir, "nan-mesh.json"), meshsharing.Config{Participate: true}); err != nil {
				t.Fatal(err)
			}
			tenant, device := adminTenant(t), adminDevice(t)
			if err := meshsharing.SaveCarrierConfig(filepath.Join(dir, localmesh.CarrierConfigName), device, carriers); err != nil {
				t.Fatal(err)
			}
			svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
			ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
			got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
			if err != nil || got.GetState() != "pending-runtime" || got.GetRuntimeAvailable() {
				t.Fatalf("saved %s opt-in reported as disabled or active: %+v %v", name, got, err)
			}
		})
	}
}

func TestLocalMeshStatusShowsEachCarrier(t *testing.T) {
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	svc.SetRuntimeStatusSource(func() LocalMeshRuntimeStatus {
		return LocalMeshRuntimeStatus{Available: true, State: "degraded", Carriers: map[string]string{
			localmesh.CarrierEthernet:           "ok (eth0)",
			localmesh.CarrierInfrastructureWiFi: "fault (bind failed)",
			localmesh.CarrierLiteUSB:            "waiting for relay",
			"ble":                               "no hardware",
			"nan":                               "ok",
		}}
	})
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	detail := "Carriers: Ethernet: ok (eth0); Infrastructure Wi-Fi: fault (bind failed); Bluetooth: no hardware; Wi-Fi Aware: disabled; Lite USB: waiting for relay."
	if err != nil || got.GetDetail() != detail {
		t.Fatalf("expected %q, got %q, %v", detail, got.GetDetail(), err)
	}
}

func TestLocalMeshStatusWaitsForNewCarrierSnapshot(t *testing.T) {
	tenant, device := adminTenant(t), adminDevice(t)
	dir := t.TempDir()
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	path := filepath.Join(dir, localmesh.CarrierConfigName)
	snapshot, err := localmesh.ReadTCPConfigSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime := LocalMeshRuntimeStatus{Available: true, State: "mesh-active", CarrierConfig: string(snapshot), Carriers: map[string]string{"ble": "ok"}}
	svc.SetRuntimeStatusSource(func() LocalMeshRuntimeStatus { return runtime })
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ble: proto.Bool(false)}); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetState() != "pending-runtime" || got.GetRuntimeAvailable() ||
		!strings.Contains(got.GetDetail(), "Bluetooth: disabled") {
		t.Fatalf("previous carrier config was still credited as active: %+v %v", got, err)
	}
	snapshot, err = localmesh.ReadTCPConfigSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime.CarrierConfig = string(snapshot)
	runtime.Carriers = map[string]string{"ethernet": "ok"}
	got, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetState() != "mesh-active" || !strings.Contains(got.GetDetail(), "Ethernet: ok") {
		t.Fatalf("current carrier observation was lost: %+v %v", got, err)
	}
}

func TestLocalMeshJoinDoesNotPublishParticipationWhenCarrierSaveFails(t *testing.T) {
	tenant, device := adminTenant(t), adminDevice(t)
	dir := t.TempDir()
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	if err := meshsharing.SaveConfig(svc.sharingPath, meshsharing.Config{}); err != nil {
		t.Fatal(err)
	}
	if err := meshsharing.SaveCarrierConfig(svc.carrierPath, device, localmesh.TCPConfig{Ethernet: true, LiteUSB: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	// The active document is readable, but writing the all-off override
	// fails because a directory occupies the override path.
	if err := os.Mkdir(localmesh.DisabledCarrierConfigPath(svc.carrierPath), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Participate: proto.Bool(true), Ethernet: proto.Bool(false), LiteUsb: proto.Bool(false)})
	if status.Code(err) != codes.Internal {
		t.Fatalf("carrier write should fail: %v", err)
	}
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetConfigured().GetParticipate() || !got.GetConfigured().GetEthernet() || !got.GetConfigured().GetLiteUsb() {
		t.Fatalf("failed join changed saved policy: %+v %v", got, err)
	}
}

func TestLocalMeshSavingInheritedCarriersKeepsRuntimeCurrent(t *testing.T) {
	tenant, device := adminTenant(t), adminDevice(t)
	dir := t.TempDir()
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	snapshot, err := localmesh.ReadTCPConfigSnapshot(svc.carrierPath)
	if err != nil {
		t.Fatal(err)
	}
	svc.SetRuntimeStatusSource(func() LocalMeshRuntimeStatus {
		return LocalMeshRuntimeStatus{Available: true, State: "mesh-active", CarrierConfig: string(snapshot),
			Carriers: map[string]string{"ethernet": "ok"}}
	})
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(svc.carrierPath); err != nil {
		t.Fatalf("explicit save did not persist carrier choices: %v", err)
	}
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetState() != "mesh-active" || !got.GetRuntimeAvailable() {
		t.Fatalf("persisting the current policy invalidated its runtime: %+v %v", got, err)
	}
}

func TestCarrierLimitsPersistPartialUpdatesAndRejectInvalidBatch(t *testing.T) {
	dir := t.TempDir()
	identity := func() (meshid.Tenant, meshid.Device) { return adminTenant(t), adminDevice(t) }
	svc := NewLocalMeshAdminService(nil, dir, identity)
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	request := &pb.ConfigureLocalMeshRequest{
		Ethernet: proto.Bool(false), InfrastructureWifi: proto.Bool(false), Nan: proto.Bool(false), Ble: proto.Bool(false),
		Limits: &pb.LocalMeshCarrierLimits{
			Wifi:     &pb.LocalMeshLinkLimits{Outgoing: proto.Uint32(2), Max: proto.Uint32(3)},
			Ethernet: &pb.LocalMeshLinkLimits{Outgoing: proto.Uint32(0), Max: proto.Uint32(8)},
		},
	}
	if _, err := svc.ConfigureLocalMesh(ctx, request); err != nil {
		t.Fatal(err)
	}
	svc = NewLocalMeshAdminService(nil, dir, identity)
	result, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{InfrastructureWifi: proto.Bool(true),
		Limits: &pb.LocalMeshCarrierLimits{Wifi: &pb.LocalMeshLinkLimits{Outgoing: proto.Uint32(1)}}})
	if err != nil {
		t.Fatal(err)
	}
	limits := result.GetConfigured().GetLimits()
	if limits.GetWifi().GetOutgoing() != 1 || limits.GetWifi().GetMax() != 3 ||
		limits.GetEthernet().Outgoing == nil || limits.GetEthernet().GetOutgoing() != 0 || limits.GetEthernet().GetMax() != 8 {
		t.Fatalf("unexpected saved limits %v", limits)
	}
	_, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
		InfrastructureWifi: proto.Bool(false),
		Limits: &pb.LocalMeshCarrierLimits{Wifi: &pb.LocalMeshLinkLimits{Max: proto.Uint32(7)},
			Ble: &pb.LocalMeshLinkLimits{Outgoing: proto.Uint32(4), Max: proto.Uint32(3)}},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid limits returned %v", err)
	}
	if limits.GetEspnow() != nil {
		t.Fatal("agent advertised unsupported ESP-NOW limits")
	}
	request.Limits.Espnow = &pb.LocalMeshLinkLimits{Max: proto.Uint32(3)}
	if _, err = svc.ConfigureLocalMesh(ctx, request); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("batch containing unsupported ESP-NOW limits returned %v", err)
	}
	result, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || !result.GetConfigured().GetInfrastructureWifi() || !proto.Equal(limits, result.GetConfigured().GetLimits()) {
		t.Fatalf("invalid batch changed saved state %v, %v", result, err)
	}
}

func TestCarrierUpgradeAndRollback(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy-disabled-%t", disabled), func(t *testing.T) {
			dir := t.TempDir()
			tenant, device := adminTenant(t), adminDevice(t)
			svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
			ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
			legacy := filepath.Join(dir, "local-mesh.json")
			raw := "{\"ethernet\":true}\n"
			if disabled {
				legacy = localmesh.DisabledCarrierConfigPath(legacy)
				raw = "disabled\n"
			}
			if err := os.WriteFile(legacy, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			status, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
			if err != nil || status.GetConfigured().GetLiteUsb() || status.GetConfigured().GetEthernet() == disabled {
				t.Fatalf("upgraded: %v %v", status, err)
			}
			for _, usb := range []bool{true, false, true} {
				_, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{LiteUsb: proto.Bool(usb), Ethernet: proto.Bool(false)})
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
				if err != nil || cfg.LiteUSBEnabled() != usb || cfg != nil && cfg.Ethernet {
					t.Fatalf("v2 config or disabled marker did not take precedence: %v %v", cfg, err)
				}
				got, err := os.ReadFile(legacy)
				if err != nil || string(got) != raw {
					t.Fatalf("rollback file changed: %s %v", got, err)
				}
			}
			if disabled {
				if _, err := os.Stat(filepath.Join(dir, "local-mesh.json")); !os.IsNotExist(err) {
					t.Fatalf("rollback no longer sees the all-off marker: %v", err)
				}
			}
			if err := os.WriteFile(svc.carrierPath, []byte(`{"futureCarrier":{},"ethernet":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			status, err = svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
			if err != nil || status.GetConfigured().GetLiteUsb() || !status.GetConfigured().GetEthernet() {
				t.Fatalf("unknown v2 field or omitted USB: %v %v", status, err)
			}
			if err := os.WriteFile(svc.carrierPath, []byte(`{"ethernet":"bad"}`), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{}); err == nil {
				t.Fatal("malformed v2 silently fell back to v1")
			}
		})
	}
}

func TestLocalMeshRecoversUnreadableNANSchedule(t *testing.T) {
	for name, contents := range map[string]string{
		"empty file":       "",
		"damaged":          "{",
		"future field":     `{"futureBand":true}`,
		"invalid channels": `{"lowBand":{"enabled":true,"channel":99,"slots":3}}`,
	} {
		t.Run(name, func(t *testing.T) {
			tenant, device := adminTenant(t), adminDevice(t)
			svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return tenant, device })
			ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
			if err := meshsharing.SaveCarrierConfig(svc.carrierPath, device, localmesh.TCPConfig{Ethernet: true}); err != nil {
				t.Fatal(err)
			}
			path := localmesh.NANSchedulePath(svc.carrierPath)
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
			if err != nil || cfg == nil || !cfg.Ethernet || cfg.NAN || cfg.NANSchedule != nil {
				t.Fatalf("carrier config with unreadable schedule: %+v, %v", cfg, err)
			}
			// Disable the last carrier. Its schedule must remain repairable even then.
			if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(false)}); err != nil {
				t.Fatal(err)
			}
			reported, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
			if err != nil || reported.GetConfigured().GetNanLowBand().GetChannel() != 6 || reported.GetConfigured().GetNanHighBand().GetChannel() != 44 {
				t.Fatalf("status with unreadable schedule: %v, %v", reported, err)
			}
			if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
				NanHighBand: &pb.WiFiAwareDataBand{Channel: proto.Uint32(99)},
			}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("invalid repair request: %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != contents {
				t.Fatalf("unrelated carrier update changed saved schedule: %q, %v", data, err)
			}
			if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{
				NanHighBand: &pb.WiFiAwareDataBand{Channel: proto.Uint32(44)},
			}); err != nil {
				t.Fatal(err)
			}
			saved, err := localmesh.ReadNANSchedule(svc.carrierPath)
			if err != nil || saved == nil || *saved != cfg.NANSchedule.Effective() {
				t.Fatalf("explicit default failed to repair schedule: %+v, %v", saved, err)
			}
		})
	}
}

func TestCarrierEditsAcrossReupgrade(t *testing.T) {
	for _, migrated := range []bool{false, true} {
		t.Run(fmt.Sprintf("migrated-%t", migrated), func(t *testing.T) {
			dir := t.TempDir()
			tenant, device := adminTenant(t), adminDevice(t)
			svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
			ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
			legacy := filepath.Join(dir, "local-mesh.json")
			if migrated {
				if err := os.WriteFile(legacy, []byte(`{"ble":true,"ethernet":true}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(false), Limits: &pb.LocalMeshCarrierLimits{Ble: &pb.LocalMeshLinkLimits{Outgoing: proto.Uint32(2), Max: proto.Uint32(4)}}})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(svc.carrierPath)
			if err != nil || strings.Contains(string(raw), "legacyBaseline") != migrated {
				t.Fatalf("baseline: %s, %v", raw, err)
			}
			// The rolled-back operator disables BLE and enables NAN. Ethernet
			// remains enabled in v1, so its independent v2 choice must survive.
			if err := os.WriteFile(legacy, []byte(`{"ethernet":true,"nan":true,"infrastructureWifi":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			check := func(wantNAN bool) {
				t.Helper()
				cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
				if err != nil || cfg == nil || cfg.BLE || cfg.Ethernet || cfg.NAN != wantNAN || cfg.Limits.Effective("ble").Total != 4 {
					t.Fatalf("re-upgraded config %+v, %v", cfg, err)
				}
			}
			check(true)
			if err := meshsharing.ApplyRollbackEdits(svc.carrierPath, device); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte(`{"ethernet":false,"nan":true,"infrastructureWifi":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := meshsharing.ApplyRollbackEdits(svc.carrierPath, device); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte(`{"ethernet":true,"nan":true,"infrastructureWifi":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfgAfterSecond, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
			if err != nil || !cfgAfterSecond.Ethernet {
				t.Fatalf("second rollback: %+v %v", cfgAfterSecond, err)
			}
			if _, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(false), Ethernet: proto.Bool(false)}); err != nil {
				t.Fatal(err)
			}
			check(false)
			if err := os.Remove(legacy); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(localmesh.DisabledCarrierConfigPath(legacy), []byte("disabled\n"), 0600); err != nil {
				t.Fatal(err)
			}
			check(false)
			cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
			if err != nil || cfg.HasCarrier() {
				t.Fatalf("legacy all-off: %+v %v", cfg, err)
			}
		})
	}
}

func TestCarrierLimitCompatibility(t *testing.T) {
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	if err := os.WriteFile(svc.carrierPath, []byte(`{"limits":{"future":["different format"],"ble":{"outgoing":2,"max":4}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{})
	if err != nil || got.GetConfigured().GetLimits().GetBle().GetMax() != 4 {
		t.Fatalf("saved limits: %v %v", got, err)
	}
	_, err = svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Limits: &pb.LocalMeshCarrierLimits{Ble: &pb.LocalMeshLinkLimits{Max: proto.Uint32(1)}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "outgoing=2, max=1") {
		t.Fatalf("rejected pair: %v", err)
	}
}

func TestCarrierUpgradeKeepsNANSchedule(t *testing.T) {
	dir := t.TempDir()
	if err := meshsharing.SaveNANSchedule(filepath.Join(dir, "local-mesh.json"), (*localmesh.NANSchedule)(nil).Effective()); err != nil {
		t.Fatal(err)
	}
	schedule, err := localmesh.ReadNANSchedule(filepath.Join(dir, localmesh.CarrierConfigName))
	if err != nil || schedule == nil {
		t.Fatalf("upgraded schedule: %+v %v", schedule, err)
	}
}

func TestRollbackPreservesUnversionedAllOffMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, localmesh.CarrierConfigName)
	if err := os.WriteFile(localmesh.DisabledCarrierConfigPath(path), []byte("disabled\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local-mesh.json"), []byte(`{"listen":"127.0.0.1:17700"}`), 0600); err != nil {
		t.Fatal(err)
	}
	device := adminDevice(t)
	if err := meshsharing.ApplyRollbackEdits(path, device); err != nil {
		t.Fatal(err)
	}
	cfg, err := localmesh.LoadTCPConfig(path, device)
	if err != nil || cfg.HasCarrier() {
		t.Fatalf("legacy listener revived after explicit all-off: %+v %v", cfg, err)
	}
}

func TestDirectV2AllOffHonorsSubsequentLegacyEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, localmesh.CarrierConfigName)
	device := adminDevice(t)
	if err := meshsharing.SaveCarrierConfig(path, device, localmesh.TCPConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "local-mesh.json"), []byte(`{"listen":"127.0.0.1:17700"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := meshsharing.ApplyRollbackEdits(path, device); err != nil {
		t.Fatal(err)
	}
	cfg, err := localmesh.LoadTCPConfig(path, device)
	if err != nil || cfg == nil || cfg.Listen != "127.0.0.1:17700" || cfg.BLE || cfg.Ethernet {
		t.Fatalf("rollback edit on direct v2: %+v %v", cfg, err)
	}
}

func TestRollbackEditConflictingWithV2KeepsRollbackCarriers(t *testing.T) {
	dir := t.TempDir()
	tenant, device := adminTenant(t), adminDevice(t)
	svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	legacy := filepath.Join(dir, "local-mesh.json")
	if err := os.WriteFile(legacy, []byte(`{"listen":"","peers":null,"ble":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
	// Valid on the rollback agent, where Ethernet stayed off, but not with
	// the v2 Ethernet setting.
	if err := os.WriteFile(legacy, []byte(`{"listen":"","peers":null,"ble":true,"tls_listen":"0.0.0.0:43024"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := meshsharing.ApplyRollbackEdits(svc.carrierPath, device); err != nil {
		t.Fatal(err)
	}
	cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
	if err != nil || cfg.Ethernet || !cfg.BLE || cfg.TLSListen != "0.0.0.0:43024" {
		t.Fatalf("conflicting rollback edit: %+v %v", cfg, err)
	}
	if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Nan: proto.Bool(true)}); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableRollbackFileKeepsV2Settings(t *testing.T) {
	for name, contents := range map[string]string{"empty": "", "malformed": "{not json"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tenant, device := adminTenant(t), adminDevice(t)
			svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return tenant, device })
			ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
			legacy := filepath.Join(dir, "local-mesh.json")
			if err := os.WriteFile(legacy, []byte(`{"listen":"","peers":null,"ble":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: proto.Bool(true)}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			if err := meshsharing.ApplyRollbackEdits(svc.carrierPath, device); err != nil {
				t.Fatal(err)
			}
			cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, device)
			if err != nil || !cfg.Ethernet || !cfg.BLE {
				t.Fatalf("v2 settings with unreadable rollback file: %+v %v", cfg, err)
			}
			if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ble: proto.Bool(false)}); err != nil {
				t.Fatal(err)
			}
			// The rollback agent repairs its file and turns Wi-Fi on; that edit
			// still compares against the last readable baseline.
			if err := os.WriteFile(legacy, []byte(`{"listen":"","peers":null,"ble":true,"infrastructureWifi":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err = localmesh.LoadTCPConfig(svc.carrierPath, device)
			if err != nil || !cfg.Ethernet || cfg.BLE || !cfg.InfrastructureWiFi {
				t.Fatalf("rollback edit after repair: %+v %v", cfg, err)
			}
		})
	}
}
