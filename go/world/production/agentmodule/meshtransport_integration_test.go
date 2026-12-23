package agentmodule

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/world/internal/world"
	"github.com/wendylabsinc/wendy/go/world/production/appservice"
	"github.com/wendylabsinc/wendy/go/world/production/internal/testidentity"
	"github.com/wendylabsinc/wendy/go/world/production/meshtransport"
	"github.com/wendylabsinc/wendy/go/world/production/proofref"
	"github.com/wendylabsinc/wendy/go/world/production/replication"
	"github.com/wendylabsinc/wendy/go/world/production/serviceaccess"
	"github.com/wendylabsinc/wendy/go/world/production/serviceorigin"
	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
	"github.com/wendylabsinc/wendy/go/world/production/trustedtime"
)

// Actual device certificates, production signed journals and authority stores;
// only local commissioning time/roots are fixture-owned. No TLS or RPC mocks.
type meshFixtureOptions struct {
	Policy    func(*Policy)
	Clock     trustedtime.Provider
	SampleNow func() time.Time
}

func newMeshReplicaPair(t *testing.T, component string, options ...meshFixtureOptions) ([2]*moduleReplicaFixture, [2]*meshtransport.Host) {
	t.Helper()
	now := time.Now().UTC()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var pair [2]*moduleReplicaFixture
	var hosts [2]*meshtransport.Host
	devices := []string{basePolicy().Device, "spiffe://wendy.sh/tenant/" + testidentity.Tenant + "/device/33333333-3333-4333-8333-333333333333"}
	for i := range pair {
		cert := testidentity.NewWith(t, now, devices[i])
		leaf := *cert.Leaf
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}
		cert.Leaf = testidentity.Issue(t, &leaf, cert.Issuer, cert.Key.Public(), cert.IssuerKey)
		cert.ChainDER[0] = cert.Leaf.Raw
		pair[i] = &moduleReplicaFixture{cert: cert, identity: newModuleIdentity(cert), clock: &moduleClock{window: trustedtime.Interval{Earliest: now, Latest: now.Add(time.Millisecond), BootID: "mesh-fixture", Monotonic: time.Second, Domain: "physical", Authenticated: true, Source: "explicit-local-test-anchor"}}}
		pair[i].sample.Store(now.UnixNano())
		pair[i].policyOK.Store(true)
	}
	for i, f := range pair {
		f.peer = pair[1-i]
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p := basePolicy()
		p.Device = devices[i]
		if component == spatialrecord.ComponentType {
			p.ExecutionDomain = "simulation"
			p.SampleClockDomain = spatialrecord.ClockDomain("mesh-test")
		}
		p.NotBefore = now.Add(-time.Minute)
		p.NotAfter = now.Add(15 * time.Minute)
		if len(options) > 0 && options[0].Policy != nil {
			options[0].Policy(&p)
		}
		local := serviceaccess.Source{App: "com.example.replica", Service: "sensor", ComponentType: component, Stream: "spatial"}
		remote := local
		remote.Device = f.peer.cert.Principal
		p.Grants = []Grant{{App: local.App, Service: local.Service, Publish: []serviceorigin.PublishScope{{ComponentType: component, Stream: local.Stream}}}, {App: local.App, Service: "reader", Subscribe: []serviceaccess.Source{local, remote}}}
		selector := func(device string) proofref.Source {
			return proofref.Source{Tenant: p.Tenant, Site: p.Site, Device: device, App: local.App, Service: local.Service, Component: component, Stream: local.Stream}
		}
		f.config = Config{UID: os.Geteuid(), GID: os.Getegid(), Policy: p, Roots: [][]byte{f.cert.RootDER, f.peer.cert.RootDER}, Directory: filepath.Join(dir, "sockets"), JournalPath: filepath.Join(dir, "local/world.db"), CreateJournal: true, EvidenceDirectory: filepath.Join(dir, "evidence"), CreateReplication: true, Replication: &ReplicaConfig{AuthorityPath: filepath.Join(dir, "authority/state.db"), Peers: []ReplicaPeer{{Device: f.peer.cert.Principal, CredentialSHA256: replicaFingerprint(f.peer.cert.ChainDER), Generation: 1, RemotePath: filepath.Join(dir, "remote/world.db"), EvidencePath: filepath.Join(dir, "remote-evidence"), Import: []proofref.Source{selector(f.peer.cert.Principal)}, Export: []proofref.Source{selector(f.cert.Principal)}}}}}
		f.deps = Dependencies{PeerCheck: func(context.Context, appservice.Peer, serviceorigin.Scope) error { return ErrDenied }, Identity: f.identity, Clock: f.clock, SampleNow: func() time.Time { return time.Unix(0, f.sample.Load()) }, PolicyCurrent: func(context.Context) error {
			if !f.policyOK.Load() {
				return ErrDenied
			}
			return nil
		}}
		if len(options) > 0 {
			if options[0].Clock != nil {
				f.deps.Clock = options[0].Clock
			}
			if options[0].SampleNow != nil {
				f.deps.SampleNow = options[0].SampleNow
			}
		}
		f.m, err = New(ctx, f.config, f.deps)
		if err != nil {
			t.Fatalf("module %d: %v", i, err)
		}
		t.Cleanup(func() { f.m.Close() })
	}
	for i, f := range pair {
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.cert.Leaf.Raw})
		var chain []byte
		for _, der := range [][]byte{f.cert.Issuer.Raw, f.cert.RootDER, f.peer.cert.Issuer.Raw, f.peer.cert.RootDER} {
			chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
		}
		key, err := x509.MarshalPKCS8PrivateKey(f.cert.Key)
		if err != nil {
			t.Fatal(err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
		creds, err := localmesh.NewCredentials(string(certPEM), string(chain), string(keyPEM))
		clear(key)
		clear(keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		peerDevice, err := meshid.DeviceFromPrincipal(f.peer.cert.Principal)
		if err != nil {
			t.Fatal(err)
		}
		hosts[i], err = meshtransport.New(ctx, meshtransport.Config{Directory: filepath.Join(t.TempDir(), "router"), Credentials: creds, Peer: peerDevice, Service: f.m.ReplicaService(), Authenticate: f.m.AuthenticateReplicaPeer, Current: func() bool { return f.identity.Current(1) }, Invalidated: f.identity.invalidated})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { hosts[i].Close() })
		if err = f.m.StartReplication(ctx, ReplicaTransport{IncomingPeer: hosts[i].IncomingPeer, Dial: hosts[i].Dial}); err != nil {
			t.Fatal(err)
		}
	}
	return pair, hosts
}

func meshSync(t *testing.T, f *moduleReplicaFixture) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		r, err := f.m.SyncPeer(ctx, f.peer.cert.Principal)
		cancel()
		last = err
		if err == nil && r.Complete {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("actual mesh repair failed: %v", last)
}

func TestWorldReplicaOverAuthenticatedWendyNetPartitionAndOrdering(t *testing.T) {
	pair, hosts := newMeshReplicaPair(t, replication.ScalarComponent)
	a, b := pair[0], pair[1]
	link, err := meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { link() }()
	publisher := a.publisher(t, 0, 1)
	q := replicaRequest()
	q.Stream = "spatial"
	q.Timing.SampleTime = time.Unix(0, a.sample.Load())
	q.TTL = 5 * time.Second
	first := a.publish(t, publisher, q)
	meshSync(t, b)
	live := b.live(t)
	if len(live) != 1 || !bytes.Equal(live[0].Record, first.Record) {
		t.Fatal("signed original did not cross authenticated routed mesh")
	}
	link()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	_, err = b.m.SyncPeer(ctx, a.cert.Principal)
	cancel()
	if err == nil {
		t.Fatal("partition still admitted a remote round")
	}
	q.Payload = []byte(`{"sensor_type":"gas","value":8,"unit":"ppm","calibration_revision":"gas-cal-1","uncertainty":0.5}`)
	newer := a.publish(t, publisher, q)
	link, err = meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	meshSync(t, b)
	live = b.live(t)
	if len(live) != 1 || !bytes.Equal(live[0].Record, newer.Record) {
		t.Fatal("repair did not converge to latest signed version")
	}
	// A delayed original cannot replace the newer version even after a partition.
	if err = a.identity.WithCurrent(1, func() error { return a.m.admitArchived(context.Background(), first) }); err == nil {
		meshSync(t, b)
	}
	live = b.live(t)
	if len(live) != 1 || !bytes.Equal(live[0].Record, newer.Record) {
		t.Fatal("reordered original replaced latest")
	}
	b.sample.Add(int64(6 * time.Second))
	b.clock.mu.Lock()
	b.clock.window.Earliest = b.clock.window.Earliest.Add(6 * time.Second)
	b.clock.window.Latest = b.clock.window.Latest.Add(6 * time.Second)
	b.clock.window.Monotonic += 6 * time.Second
	b.clock.mu.Unlock()
	if len(b.live(t)) != 0 {
		t.Fatal("expired sample remained live")
	}
	// A real TLS client presents the wrong enrolled device certificate over
	// the already authenticated IPv6 route. Server attribution must refuse it.
	unauthorizedCtx, unauthorizedCancel := context.WithTimeout(context.Background(), 2*time.Second)
	unauthorized, unauthorizedErr := grpc.DialContext(unauthorizedCtx, "passthrough:///wrong-device", grpc.WithBlock(), grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, NextProtos: []string{"h2"}, Certificates: []tls.Certificate{{Certificate: b.cert.ChainDER, PrivateKey: b.cert.Key}}})), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return hosts[0].Network.DialContext(ctx, netip.AddrPortFrom(hosts[1].Network.Address(), meshtransport.AgentPort).String())
	}))
	unauthorizedCancel()
	if unauthorizedErr == nil {
		unauthorized.Close()
		t.Fatal("wrong enrolled certificate admitted by actual server TLS")
	}
	if _, err = hosts[0].Dial(context.Background(), a.cert.Principal); err == nil {
		t.Fatal("uncommissioned peer accepted")
	}
}

func spatialMeshRequest(t *testing.T, f *moduleReplicaFixture, kind string) serviceorigin.PublishRequest {
	t.Helper()
	stamp := time.Unix(0, f.sample.Load())
	observation := spatialrecord.Observation{Version: 1, Kind: kind, RobotID: "scout", RunID: "mesh-test", SimulationEpoch: 2, SimulationNS: int64(time.Second), SimulationAnchorUnixNS: stamp.Add(-time.Second).UnixNano(), CapturedUnixNS: stamp.UnixNano(), Frame: f.config.Policy.Frames[0], Axes: spatialrecord.Axes, BlueprintSHA256: strings.Repeat("a", 64), Method: "fixture-rendered-camera-lidar", ConfidenceMeaning: spatialrecord.ConfidenceMeaning, Quality: .8, PositionM: []float64{1, 2, 1.8}, QuaternionWXYZ: []float64{1, 0, 0, 0}, Covariance: make([]float64, 36), Evidence: []spatialrecord.Evidence{{RecordID: "capture/42", SHA256: strings.Repeat("b", 64), MediaType: "application/json", Size: 200}}}
	for i := 0; i < 6; i++ {
		observation.Covariance[i*6+i] = .01
	}
	if kind == "sighting" {
		observation.QuaternionWXYZ = nil
		observation.Covariance = []float64{.01, 0, 0, 0, .01, 0, 0, 0, .01}
	}
	if kind == "map_revision" {
		observation.PositionM = nil
		observation.QuaternionWXYZ = nil
		observation.Covariance = nil
		observation.MapRevision = &spatialrecord.Revision{ParentSHA256: observation.BlueprintSHA256, SHA256: strings.Repeat("c", 64), Status: "proposed"}
	}
	raw, err := spatialrecord.Encode(observation)
	if err != nil {
		t.Fatal(err)
	}
	return serviceorigin.PublishRequest{Entity: "scout/" + kind, ComponentType: spatialrecord.ComponentType, Stream: "spatial", Frame: observation.Frame, Timing: world.Timing{SampleTime: stamp, ClockDomain: spatialrecord.ClockDomain(observation.RunID), ErrorKnown: true}, TTL: observation.Lifetime(), Payload: raw, Provenance: world.Provenance{Origin: world.Inferred, AppVersion: spatialrecord.AppVersion, ModelID: observation.Method, ModelVersion: "test-v1", Inputs: []world.Input{{ID: "capture/42", Origin: world.Simulated, Simulation: &world.SimulationContext{RunID: "mesh-test", ScenarioVersion: "1", ClockDomain: spatialrecord.ClockDomain("mesh-test")}}}}}
}

func TestSpatialObservationsOverAuthenticatedWendyNet(t *testing.T) {
	pair, hosts := newMeshReplicaPair(t, spatialrecord.ComponentType)
	a, b := pair[0], pair[1]
	link, err := meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { link() }()
	publisher := a.publisher(t, 0, 1)
	_ = b.publisher(t, 1, 1)
	originals := map[string]serviceorigin.SignedRecord{}
	for _, kind := range []string{"pose", "sighting", "map_revision"} {
		originals[kind] = a.publish(t, publisher, spatialMeshRequest(t, a, kind))
		a.m.offerReplicaLatest(originals[kind])
	}
	originalsToReplay, err := a.m.TakeReplicaLatest(context.Background(), b.cert.Principal)
	if err != nil || len(originalsToReplay) == 0 {
		t.Fatalf("latest queue: %d %v", len(originalsToReplay), err)
	}
	meshSync(t, b)
	if len(b.live(t)) != 3 {
		t.Fatal("spatial originals missing from verified remote store")
	}
	for _, proof := range b.live(t) {
		record, err := spatialrecord.Decode(func() []byte {
			var r serviceorigin.Record
			_ = json.Unmarshal(proof.Record, &r)
			return r.Publication.Payload
		}())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(proof.Record, originals[record.Kind].Record) {
			t.Fatal("original signed spatial payload changed")
		}
		if record.Kind == "map_revision" && record.MapRevision.Status != "proposed" {
			t.Fatal("map proposal gained acceptance authority")
		}
	}
	link()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	_, err = b.m.SyncPeer(ctx, a.cert.Principal)
	cancel()
	if err == nil {
		t.Fatal("partition did not stop repair")
	}
	newer := spatialMeshRequest(t, a, "pose")
	var o spatialrecord.Observation
	o, err = spatialrecord.Decode(newer.Payload)
	if err != nil {
		t.Fatal(err)
	}
	o.PositionM[0] = 1.25
	newer.Payload, err = spatialrecord.Encode(o)
	if err != nil {
		t.Fatal(err)
	}
	latest := a.publish(t, publisher, newer)
	link, err = meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	meshSync(t, b)
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	connection, err := hosts[0].Dial(ctx, b.cert.Principal)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = a.m.SendReplicaLatest(context.Background(), b.cert.Principal, connection, originalsToReplay)
	connection.Close.Close()
	found := false
	for _, p := range b.live(t) {
		var r serviceorigin.Record
		json.Unmarshal(p.Record, &r)
		if r.Publication.Entity == "scout/pose" {
			found = bytes.Equal(p.Record, latest.Record)
		}
	}
	if !found {
		t.Fatal("delayed latest-forward batch rolled back pose")
	}
	// Advance only authenticated physical time: the simulation clock is paused.
	// Forwarding/repair must not turn old capture time into a fresh TTL.
	b.clock.mu.Lock()
	b.clock.window.Earliest = b.clock.window.Earliest.Add(6 * time.Second)
	b.clock.window.Latest = b.clock.window.Latest.Add(6 * time.Second)
	b.clock.window.Monotonic += 6 * time.Second
	b.clock.mu.Unlock()
	scope := b.config.Policy.scope(b.config.Policy.Grants[1], 1)
	filtered, err := b.m.filterQueryCurrent(context.Background(), b.live(t), scope)
	if err != nil || len(filtered) != 1 {
		t.Fatalf("original physical capture cap: %d %v", len(filtered), err)
	}
	var remaining serviceorigin.Record
	json.Unmarshal(filtered[0].Record, &remaining)
	observation, err := spatialrecord.Decode(remaining.Publication.Payload)
	if err != nil || observation.Kind != "map_revision" {
		t.Fatal("expired pose/sighting exposed as live")
	}
}

// Exercise evidence byte retrieval independently of the opt-in live simulator.
func TestSpatialSourceJSONOverAuthenticatedWendyNet(t *testing.T) {
	pair, hosts := newMeshReplicaPair(t, spatialrecord.ComponentType)
	link, err := meshtransport.ConnectLoopback(context.Background(), hosts[0], hosts[1])
	if err != nil {
		t.Fatal(err)
	}
	defer link()
	origin, receiver := pair[0], pair[1]
	_ = origin.publisher(t, 0, 1)
	_ = receiver.publisher(t, 1, 1)
	source := serviceaccess.Source{Device: origin.cert.Principal, App: "com.example.replica", Service: "sensor", ComponentType: spatialrecord.ComponentType, Stream: "spatial"}
	// Valid JSON spanning multiple bounded evidence RPC responses.
	data := []byte(`{"source":"captured-simulator-sensors","padding":"` + strings.Repeat("x", 140000) + `"}`)
	want := putMedia(t, origin, source, data, "application/json", time.Unix(0, origin.sample.Load()).Add(time.Minute).UnixMilli())
	meshSync(t, receiver)
	scope := receiver.config.Policy.scope(receiver.config.Policy.Grants[1], 1)
	reader := receiver.m.bindings[bindingKey(scope.App, scope.Service)]
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, actual, err := receiver.m.fetchRemoteEvidence(ctx, scope, source, want.SHA256, reader)
	if err != nil || got != want || !bytes.Equal(actual, data) {
		t.Fatalf("authenticated complete source transfer: %v", err)
	}
	sum := sha256.Sum256(actual)
	if hex.EncodeToString(sum[:]) != want.SHA256 {
		t.Fatal("complete source digest changed")
	}
	// A digest does not authorize another source scope, even on this same peer.
	wrong := source
	wrong.Service = "uncommissioned-camera"
	if _, _, err := receiver.m.fetchRemoteEvidence(ctx, scope, wrong, want.SHA256, reader); err == nil {
		t.Fatal("digest granted access to uncommissioned source")
	}
}
