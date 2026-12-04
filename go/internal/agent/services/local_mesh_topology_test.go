package services

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func topologyFixture(t *testing.T) (meshid.Device, localmesh.NodeSnapshot, time.Time) {
	t.Helper()
	self := adminDevice(t)
	peer, err := meshid.ParseDevice(self.Tenant(), adminPeerID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	origin := localmesh.RouteOrigin{Prefix: netip.PrefixFrom(peer.MeshAddress(), 128), RouterID: 7, Seqno: 9}
	return self, localmesh.NodeSnapshot{
		Self: self, CapturedAt: now, Peers: 2,
		Links:               []localmesh.PeerLink{{ID: 2, Device: peer, Cost: 4096, Transport: "ble"}, {ID: 1, Device: peer, Cost: 64, Transport: "ethernet"}},
		Devices:             []localmesh.Manifest{{Version: localmesh.ManifestVersionRoute, Device: peer.UUID(), Revision: 42, Name: "peer", AgentPort: 50052, AgentTransport: localmesh.AgentMTLS, Platform: localmesh.PlatformWendyOS, Caps: []string{"sensors"}, Issued: now.Add(-time.Second).UnixMilli(), Expires: now.Add(time.Minute).UnixMilli(), Route: &origin}},
		Routes:              []babel.Route{{Prefix: origin.Prefix, RouterID: origin.RouterID, Seqno: origin.Seqno, Metric: 128, Link: 1, NextHop: netip.MustParseAddr("fe80::2")}, {Prefix: netip.PrefixFrom(self.MeshAddress(), 128), Local: true}},
		RouteAuthorizations: map[localmesh.RouteOrigin]bool{origin: true},
	}, now
}

func TestLocalMeshTopologyWithRetiredCarrierConfig(t *testing.T) {
	self, snapshot, _ := topologyFixture(t)
	for _, body := range []string{
		`{"ethernet":true,"leafListen":"0.0.0.0:43024","leafBLEPeers":[],"leafTimeURL":""}`,
		`{"leafListen":"0.0.0.0:43024"}`,
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "local-mesh.json")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		svc := NewLocalMeshAdminService(nil, dir, func() (meshid.Tenant, meshid.Device) { return self.Tenant(), self })
		svc.SetTopologySource(func() localmesh.NodeSnapshot { return snapshot })
		ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
		got, err := svc.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
		if err != nil || !got.GetRuntimeAvailable() || len(got.GetPeers()) != 2 || got.GetStatus() == nil {
			t.Fatalf("topology with retired config: %v %v", got, err)
		}
		if _, err := svc.GetLocalMeshStatus(ctx, &pb.GetLocalMeshStatusRequest{}); err != nil {
			t.Fatalf("status with retired config: %v", err)
		}
		enabled := true
		if _, err := svc.ConfigureLocalMesh(ctx, &pb.ConfigureLocalMeshRequest{Ethernet: &enabled}); err != nil {
			t.Fatalf("configure with retired config: %v", err)
		}
		legacy, err := os.ReadFile(path)
		if err != nil || string(legacy) != body {
			t.Fatalf("changed retired config needed for rollback: %s %v", legacy, err)
		}
		saved, err := os.ReadFile(svc.carrierPath)
		if err != nil || bytes.Contains(saved, []byte("leaf")) {
			t.Fatalf("retired fields persisted: %s %v", saved, err)
		}
		cfg, err := localmesh.LoadTCPConfig(svc.carrierPath, self)
		if err != nil || cfg == nil || !cfg.Ethernet || cfg.TLSListen != "" {
			t.Fatalf("saved carriers: %+v %v", cfg, err)
		}
	}
}

func TestLocalMeshTopologyAuthorizationAndIdentityChange(t *testing.T) {
	self, snapshot, _ := topologyFixture(t)
	current := self
	svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return current.Tenant(), current })
	reads := 0
	svc.SetTopologySource(func() localmesh.NodeSnapshot { reads++; return snapshot })
	for _, ctx := range []context.Context{context.Background(), ctxWithIdentity(t, self.Principal()), ctxWithIdentity(t, userPrincipal(otherTenantID, "bob"))} {
		if _, err := svc.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{}); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("unauthorized topology: %v", err)
		}
	}
	if reads != 0 {
		t.Fatal("unauthorized caller read topology")
	}
	ctx := ctxWithIdentity(t, userPrincipal(adminTenantID, "alice"))
	got, err := svc.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{})
	if err != nil || !got.GetRuntimeAvailable() || got.GetStatus() == nil || got.GetSelfDeviceId() != self.UUID().String() {
		t.Fatalf("topology: %v %v", got, err)
	}
	otherTenant, _ := meshid.ParseTenant(otherTenantID)
	svc.SetTopologySource(func() localmesh.NodeSnapshot {
		current = meshid.NewDevice(otherTenant, self.UUID())
		return snapshot
	})
	if _, err := svc.GetLocalMeshTopology(ctx, &pb.GetLocalMeshTopologyRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("enrollment replaced during snapshot: %v", err)
	}
}

// A local socket caller has no tenant of its own for the second authorization
// to reject, so a re-enrollment during the read must be caught by the device
// comparison instead of returning the old tenant's snapshot.
func TestLocalMeshTopologyLocalSocketIdentityChange(t *testing.T) {
	self, snapshot, _ := topologyFixture(t)
	current := self
	svc := NewLocalMeshAdminService(nil, t.TempDir(), func() (meshid.Tenant, meshid.Device) { return current.Tenant(), current })
	otherTenant, _ := meshid.ParseTenant(otherTenantID)
	svc.SetTopologySource(func() localmesh.NodeSnapshot {
		current = meshid.NewDevice(otherTenant, self.UUID())
		return snapshot
	})
	if _, err := svc.GetLocalMeshTopology(localAdminSocketCtx(), &pb.GetLocalMeshTopologyRequest{}); status.Code(err) != codes.Aborted {
		t.Fatalf("enrollment replaced during local socket snapshot: %v", err)
	}
}

func TestLocalMeshTopologySeparatesLinksRoutesAndLeaseTrust(t *testing.T) {
	self, snapshot, now := topologyFixture(t)
	got := projectLocalMeshTopology(self, snapshot, now)
	if len(got.Peers) != 2 || got.Peers[0].LinkId != 1 || got.Peers[0].Transport != "ethernet" || got.Peers[1].Transport != "ble" {
		t.Fatalf("parallel carrier projection: %v", got.Peers)
	}
	if len(got.Routes) != 2 || len(got.Announcements) != 1 {
		t.Fatalf("route/announcement projection: %v", got)
	}
	hint := got.Announcements[0]
	if hint.AgentPort != 50052 || hint.AgentTransport != localmesh.AgentMTLS || hint.Platform != localmesh.PlatformWendyOS || len(hint.Caps) != 1 || hint.Caps[0] != "sensors" {
		t.Fatalf("verified agent hints lost: %v", hint)
	}
	var remote *pb.LocalMeshRoute
	for _, route := range got.Routes {
		if !route.Local {
			remote = route
		}
	}
	if remote == nil || !remote.OriginAuthorized || remote.LinkId != 1 || remote.NextHopPrincipal != snapshot.Links[1].Device.Principal() || remote.NextHopAddress != "fe80::2" || remote.Metric != 128 {
		t.Fatalf("selected next hop: %v", remote)
	}
	if got.Announcements[0].TrustState != "verified-at-snapshot" || got.CapturedAtUnixMs != snapshot.CapturedAt.UnixMilli() {
		t.Fatalf("observation timestamp or trust changed: %v", got)
	}
	for _, tc := range []struct {
		name   string
		change func(*localmesh.NodeSnapshot)
	}{
		{"expired lease", func(s *localmesh.NodeSnapshot) { s.Devices[0].Expires = now.UnixMilli() }},
		{"origin mismatch", func(s *localmesh.NodeSnapshot) { s.Routes[0].RouterID++ }},
		{"sequence mismatch", func(s *localmesh.NodeSnapshot) { s.Routes[0].Seqno++ }},
		{"authorization rejected", func(s *localmesh.NodeSnapshot) { s.RouteAuthorizations = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, view, _ := topologyFixture(t)
			tc.change(&view)
			for _, route := range projectLocalMeshTopology(self, view, now).Routes {
				if !route.Local && route.OriginAuthorized {
					t.Fatal("invalid lease claimed authorized")
				}
			}
		})
	}
}

func TestLocalMeshTopologyUsesReceiverLeaseForSkewedSignedDates(t *testing.T) {
	for _, tc := range []struct {
		name         string
		signedOffset time.Duration
		remaining    time.Duration
	}{
		{"behind 598 seconds", -598 * time.Second, time.Minute},
		{"ahead 598 seconds", 598 * time.Second, time.Minute},
		{"expired despite future signed dates", 598 * time.Second, -time.Second},
		{"expired at receiver deadline", -598 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			self, snapshot, now := topologyFixture(t)
			manifest := &snapshot.Devices[0]
			manifest.Issued = now.Add(tc.signedOffset).UnixMilli()
			manifest.Expires = now.Add(tc.signedOffset + 2*time.Minute).UnixMilli()
			manifest.AdmittedUntil = now.Add(tc.remaining)
			manifest.Services = []localmesh.ManifestService{{Mesh: "lab", AppID: "app", ServiceID: "sensor", Type: "_sensor._tcp", Instance: "Sensor", Port: 8080}}
			before, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			got := projectLocalMeshTopology(self, snapshot, now, true)
			if len(got.Announcements) != 1 {
				t.Fatalf("announcement lost: %v", got)
			}
			hint := got.Announcements[0]
			wantExpiry := now.Add(tc.remaining).UnixMilli()
			if hint.ExpiresAtUnixMs != wantExpiry || hint.IssuedAtUnixMs != manifest.Issued || got.CapturedAtUnixMs != snapshot.CapturedAt.UnixMilli() {
				t.Fatalf("receiver lease or original observation metadata changed: %v", got)
			}
			var remote *pb.LocalMeshRoute
			for _, route := range got.Routes {
				if !route.Local {
					remote = route
				}
			}
			live := tc.remaining > 0
			if remote == nil || remote.SignedRouteExpiresAtUnixMs != hint.ExpiresAtUnixMs || remote.OriginAuthorized != live {
				t.Fatalf("route must bind the same receiver lease: %v", remote)
			}
			if (len(hint.Services) > 0) != live {
				t.Fatalf("service visibility must inherit receiver lease: %v", hint)
			}
			// AdmittedUntil is deliberately excluded from signed serialization;
			// projection must not rewrite the immutable dates or snapshot itself.
			after, err := json.Marshal(manifest)
			if err != nil || string(before) != string(after) || manifest.AdmittedUntil != now.Add(tc.remaining) {
				t.Fatalf("projection mutated source snapshot: %s / %s (%v)", before, after, err)
			}
		})
	}
}

func TestLocalMeshTopologyTenantAndPrefixFiltering(t *testing.T) {
	self, snapshot, now := topologyFixture(t)
	otherTenant, _ := meshid.ParseTenant(otherTenantID)
	foreign := meshid.NewDevice(otherTenant, uuid.New())
	snapshot.Links = append(snapshot.Links, localmesh.PeerLink{ID: 3, Device: foreign, Cost: 64})
	snapshot.Routes = append(snapshot.Routes, babel.Route{Prefix: netip.PrefixFrom(foreign.MeshAddress(), 128), Link: 3})
	got := projectLocalMeshTopology(self, snapshot, now)
	if len(got.Peers) != 2 || len(got.Routes) != 2 {
		t.Fatalf("foreign route/link exposed: %v", got)
	}
	snapshot.Devices[0].Route.Prefix = netip.MustParsePrefix("fd00::/8")
	got = projectLocalMeshTopology(self, snapshot, now)
	if len(got.Announcements) != 0 || len(got.Routes) != 1 {
		t.Fatalf("aggregate claim exposed: %v", got)
	}
	snapshot.Self = foreign
	got = projectLocalMeshTopology(self, snapshot, now)
	if got.RuntimeAvailable || got.CapturedAtUnixMs != 0 || len(got.Peers)+len(got.Routes)+len(got.Announcements) != 0 {
		t.Fatal("old enrollment snapshot exposed")
	}
}

func TestLocalMeshTopologyBounds(t *testing.T) {
	self := adminDevice(t)
	now := time.Now()
	snapshot := localmesh.NodeSnapshot{Self: self, CapturedAt: now}
	for i := 0; i < maxTopologyEntries+1; i++ {
		peer := meshid.NewDevice(self.Tenant(), uuid.New())
		id := babel.LinkID(i + 1)
		origin := localmesh.RouteOrigin{Prefix: netip.PrefixFrom(peer.MeshAddress(), 128), RouterID: babel.RouterID(id), Seqno: 1}
		snapshot.Links = append(snapshot.Links, localmesh.PeerLink{ID: id, Device: peer, Cost: 64})
		snapshot.Devices = append(snapshot.Devices, localmesh.Manifest{Version: localmesh.ManifestVersionRoute, Device: peer.UUID(), Revision: 1, Route: &origin})
		snapshot.Routes = append(snapshot.Routes, babel.Route{Prefix: origin.Prefix, Link: id})
	}
	got := projectLocalMeshTopology(self, snapshot, now)
	if !got.Truncated || len(got.Peers) != maxTopologyEntries || len(got.Routes) != maxTopologyEntries || len(got.Announcements) != maxTopologyEntries {
		t.Fatalf("unbounded topology: peers=%d routes=%d announcements=%d truncated=%v", len(got.Peers), len(got.Routes), len(got.Announcements), got.Truncated)
	}
}
