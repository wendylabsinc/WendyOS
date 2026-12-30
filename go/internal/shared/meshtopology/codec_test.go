package meshtopology

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	refs "github.com/wendylabsinc/wendy/go/proto/gen/meshrefspb/v1"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

var tenant, _ = meshid.ParseTenant("00000000-0000-0000-0000-000000000000")

func device(n int) meshid.Device {
	var id uuid.UUID
	binary.BigEndian.PutUint32(id[12:], uint32(n))
	return meshid.NewDevice(tenant, id)
}

func ring(n int) Graph {
	g := Graph{Tenant: tenant, Reports: make(map[meshid.Device]Report), Details: make(map[meshid.Device]Detail)}
	for i := range n {
		d := device(i)
		g.Reports[d] = Report{Links: []Link{{ID: 1, Peer: device((i + n - 1) % n), Transport: "infrastructure-wifi", Cost: 128}, {ID: 2, Peer: device((i + 1) % n), Transport: "infrastructure-wifi", Cost: 128}}}
		g.Details[d] = Detail{Name: fmt.Sprintf("unit-%02d", i+1), Platform: "WendyOS", AgentVersion: "1.2.3", OS: "linux", OSVersion: "6.12", DeviceType: "SBC", CPUArchitecture: "arm64", Caps: []string{"sensors"}}
	}
	return g
}

func encode(t *testing.T, e *Encoder, g Graph) *pb.TopologyFrame {
	t.Helper()
	f, err := e.Encode(g)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func replay(t *testing.T, d *Decoder, f *pb.TopologyFrame) Graph {
	t.Helper()
	b, err := proto.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	v := new(pb.TopologyFrame)
	if err := proto.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
	g, ok, err := d.Apply(v)
	if err != nil || !ok {
		t.Fatalf("decode (ok=%v): %v, %s", ok, err, f)
	}
	return g
}

func TestCompactWatch(t *testing.T) {
	g := ring(16)
	a := device(0)
	enc := NewEncoder(tenant, meshid.Device{}, true)
	dec := NewDecoder(meshid.Tenant{}, meshid.Device{}, true)
	f := encode(t, enc, g)
	if n := proto.Size(f); n > 881 {
		t.Fatalf("baseline uses %d bytes", n)
	}
	got := replay(t, dec, f)
	if got.Tenant != tenant || !reflect.DeepEqual(got.Details, g.Details) || len(got.Reports) != 16 {
		t.Fatal("incomplete baseline")
	}
	// Returned graph must not alias decoder state.
	got.Reports[a].Links[1].Cost = 5
	got.Details[a].Caps[0] = "other"
	if f := encode(t, enc, g); f != nil {
		t.Fatal("unchanged", f)
	}
	g.Reports[a].Links[0].Cost = 64
	f = encode(t, enc, g)
	if !proto.Equal(f, &pb.TopologyFrame{SetCost: []uint32{0}}) || proto.Size(f) != 2 {
		t.Fatal(f)
	}
	got = replay(t, dec, f)
	if got.Reports[a].Links[0].Cost != 64 || got.Reports[a].Links[1].Cost != 128 || got.Details[a].Caps[0] != "sensors" {
		t.Fatal(got)
	}
	// The reporter may reorder unchanged links.
	slices.Reverse(g.Reports[a].Links)
	if f := encode(t, enc, g); f != nil {
		t.Fatal("reordered", f)
	}
	r := g.Reports[a]
	r.Links = r.Links[:1]
	g.Reports[a] = r
	f = encode(t, enc, g)
	if !proto.Equal(f, &pb.TopologyFrame{DropLink: []uint32{1}}) || proto.Size(f) != 2 {
		t.Fatal(f)
	}
	replay(t, dec, f)
	// Adding a parallel link reuses the lowest slot but gets a new ID.
	r.Links = append(r.Links, Link{ID: 3, Peer: device(1), Transport: "ble", Cost: 4096})
	g.Reports[a] = r
	f = encode(t, enc, g)
	if !proto.Equal(f, &pb.TopologyFrame{Add: []uint32{1, 2, 98}}) || proto.Size(f) != 5 {
		t.Fatal(f)
	}
	got = replay(t, dec, f)
	if links := got.Reports[a].Links; len(links) != 2 || links[0].ID == 1 || links[0].Transport != "ble" || links[0].Peer != links[1].Peer {
		t.Fatal(links)
	}
	g.Reports[a].Links[1].Cost = 733
	f = encode(t, enc, g)
	if !proto.Equal(f, &pb.TopologyFrame{SetExactCost: []uint32{733}}) {
		t.Fatal(f)
	}
	if got := replay(t, dec, f); got.Reports[a].Links[0].Cost != 733 {
		t.Fatal(got)
	}
}

func TestMetadataChanges(t *testing.T) {
	g := ring(3)
	a := device(0)
	enc := NewEncoder(tenant, meshid.Device{}, true)
	dec := NewDecoder(tenant, meshid.Device{}, true)
	replay(t, dec, encode(t, enc, g))
	d := g.Details[a]
	d.Name = "north"
	g.Details[a] = d
	f := encode(t, enc, g)
	if proto.Size(f) != 17 || !slices.Equal(f.Directory.Text, []string{"north"}) || len(f.Directory.Patches) != 1 {
		t.Fatal(f)
	}
	if got := replay(t, dec, f); !reflect.DeepEqual(got.Details[a], d) {
		t.Fatal(got)
	}
	d.OSVersion = ""
	d.Caps = []string{"gpu", "npu"}
	g.Details[a] = d
	f = encode(t, enc, g)
	patch := f.Directory.Patches[0].Changed
	if patch.OsVersion == nil || *patch.OsVersion != 0 || len(patch.RemoveCaps) != 1 || len(patch.AddCaps) != 2 || patch.Name != nil {
		t.Fatal(f)
	}
	if got := replay(t, dec, f); !reflect.DeepEqual(got.Details[a], d) {
		t.Fatal(got)
	}
	slices.Reverse(g.Details[a].Caps)
	if f := encode(t, enc, g); f != nil {
		t.Fatal(f)
	}
	delete(g.Details, a)
	got := replay(t, dec, encode(t, enc, g))
	if d := got.Details[a]; !d.Unavailable || d.Name != "" || len(d.Caps) != 0 {
		t.Fatal(d)
	}
	g.Details[a] = d
	f = encode(t, enc, g)
	if len(f.Directory.Text) != 0 {
		t.Fatal("retransmitted metadata", f)
	}
	got = replay(t, dec, f)
	if got.Details[a].Unavailable || got.Details[a].Name != "north" {
		t.Fatal(got)
	}
}

func TestDirectWire(t *testing.T) {
	g := ring(3)
	src := device(0)
	g.Reports = map[meshid.Device]Report{src: g.Reports[src]}
	e, d := NewEncoder(tenant, src, false), NewDecoder(tenant, src, false)
	f := encode(t, e, g)
	if f.Directory != nil || len(f.Define.DeviceUuids) != 32 || !slices.Equal(f.Rows, []uint32{16, 2, 17, 1, 17}) {
		t.Fatal(f)
	}
	got := replay(t, d, f)
	if len(got.Details) != 0 || got.Reports[src].Links[0].Peer != device(2) {
		t.Fatal(got)
	}
	delete(g.Details, src)
	if f := encode(t, e, g); f != nil {
		t.Fatal(f)
	}
	g.Reports[src] = Report{Status: Stale, StaleAge: 12}
	f = encode(t, e, g)
	if !proto.Equal(f, &pb.TopologyFrame{DropLink: []uint32{1, 2}, SetStatus: []uint32{1}}) {
		t.Fatal(f)
	}
	replay(t, d, f)
	g.Reports[src] = Report{Status: Stale, StaleAge: 15}
	if f := encode(t, e, g); f != nil {
		t.Fatal(f)
	}
	g.Reports[src] = Report{Links: []Link{{ID: 4, Peer: device(1), Cost: 1024, Transport: "nan"}}}
	f = encode(t, e, g)
	if !proto.Equal(f, &pb.TopologyFrame{SetStatus: []uint32{0}, Add: []uint32{1, 67}}) {
		t.Fatal(f)
	}
	if got := replay(t, d, f); len(got.Reports[src].Links) != 1 {
		t.Fatal(got)
	}
}

func TestBaselineChunksAndReset(t *testing.T) {
	for _, public := range []bool{false, true} {
		g := ring(132)
		g.Partial = true
		r := g.Reports[device(1)]
		r.Status = Stale
		r.StaleAge = 84
		g.Reports[device(1)] = r
		f := encode(t, NewEncoder(tenant, meshid.Device{}, public), g)
		want := replay(t, NewDecoder(tenant, meshid.Device{}, public), f)
		parts, err := Chunk(f, 217)
		if err != nil || len(parts) < 2 {
			t.Fatalf("chunk: %v", err)
		}
		d := NewDecoder(tenant, meshid.Device{}, public)
		for i, part := range parts {
			if proto.Size(part) > 217 {
				t.Fatal("oversized chunk", i)
			}
			got, ok, err := d.Apply(part)
			if err != nil || ok != (i == len(parts)-1) {
				t.Fatalf("part %d: ok=%v err=%v", i, ok, err)
			}
			if ok && !reflect.DeepEqual(got, want) {
				t.Fatal("chunked baseline differs")
			}
		}
		if public {
			reset := ring(4)
			resetFrame := encode(t, NewEncoder(tenant, meshid.Device{}, true), reset)
			got := replay(t, d, resetFrame)
			fresh := replay(t, NewDecoder(tenant, meshid.Device{}, true), resetFrame)
			if !reflect.DeepEqual(got, fresh) || !reflect.DeepEqual(got.Details, reset.Details) {
				t.Fatal(got)
			}
		}
	}
}

func TestOperatorEndpoints(t *testing.T) {
	op, err := meshid.PeerFromPrincipal("spiffe://wendy.sh/tenant/" + tenant.String() + "/operator/test%7Creader")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := op.WithInstance(device(2).UUID())
	b, _ := op.WithInstance(device(3).UUID())
	g := ring(3)
	g.Reports[a] = Report{Status: Unsupported}
	g.Reports[b] = Report{Status: Unsupported}
	enc, dec := NewEncoder(tenant, meshid.Device{}, true), NewDecoder(tenant, meshid.Device{}, true)
	f := encode(t, enc, g)
	if len(f.Directory.Endpoints.Operators) != 2 {
		t.Fatal(f)
	}
	got := replay(t, dec, f)
	if got.Reports[a].Status != Unsupported || got.Reports[b].Status != Unsupported || !got.Details[b].Unavailable {
		t.Fatal(got)
	}
	delete(g.Reports, a)
	f = encode(t, enc, g)
	if !slices.Equal(f.DropReporter, []uint32{4}) || !slices.Equal(f.Directory.Leave, []uint32{4}) {
		t.Fatal(f)
	}
	replay(t, dec, f)
	g.Reports[a] = Report{Status: Unavailable}
	f = encode(t, enc, g)
	if f.Directory.Endpoints != nil || !slices.Equal(f.Directory.Rejoin, []uint32{4}) {
		t.Fatal(f)
	}
	replay(t, dec, f)
}

func TestMalformedFrames(t *testing.T) {
	f := encode(t, NewEncoder(tenant, meshid.Device{}, true), ring(3))
	bad := []*pb.TopologyFrame{
		nil, {}, {Snapshot: 99}, {Rows: []uint32{1, 0}},
		{DropLink: []uint32{1, 1}}, {DropLink: []uint32{0}},
		{DropLink: []uint32{1}, SetCost: []uint32{0}},
		{SetExactCost: []uint32{1}, SetCost: []uint32{0}},
		{SetStatus: []uint32{8, 8}}, {SetStatus: []uint32{15}},
		{SetStatus: []uint32{8}, DropReporter: []uint32{1}},
		{DropReporter: []uint32{2}, DropLink: []uint32{3}},
		{SetCost: []uint32{7}}, {SetExactCost: []uint32{0}},
		{Add: []uint32{1, 1, 17}}, {Add: []uint32{1, 2}},
		{Add: []uint32{1, 2, 255 << 24}}, {Add: []uint32{4, 1, 17}},
		{Directory: &pb.Directory{Leave: []uint32{3}}},
		{Directory: &pb.Directory{Patches: []*pb.DetailPatch{{Endpoint: 1, Changed: &pb.Detail{Name: proto.Uint32(999)}}}}},
		{Directory: &pb.Directory{Endpoints: &refs.Definitions{DeviceUuids: make([]byte, 16)}, Initial: []*pb.Detail{{}}}},
		{Define: &refs.Definitions{DeviceUuids: make([]byte, 16)}},
	}
	for i, b := range bad {
		dec := NewDecoder(tenant, meshid.Device{}, true)
		replay(t, dec, f)
		if _, _, err := dec.Apply(b); err == nil {
			t.Fatalf("%d: accepted %v", i, b)
		}
		// A failed edit must not have mutated the last committed graph.
		if got := replay(t, dec, &pb.TopologyFrame{SetCost: []uint32{0}}); got.Reports[device(0)].Links[0].Cost != 64 {
			t.Fatal(got)
		}
	}
	other, _ := meshid.ParseTenant("00000000-0000-0000-0000-000000000001")
	if _, _, err := NewDecoder(other, meshid.Device{}, true).Apply(f); !errors.Is(err, ErrInvalid) {
		t.Fatal("tenant mismatch", err)
	}
	if _, _, err := NewDecoder(tenant, meshid.Device{}, true).Apply(&pb.TopologyFrame{DropLink: []uint32{1}}); err == nil {
		t.Fatal("first delta accepted")
	}
}

func TestProjectedMetadata(t *testing.T) {
	now := time.Now()
	s := localmesh.NodeSnapshot{Self: device(1), Links: []localmesh.PeerLink{{ID: 1, Device: device(2), Transport: "quic", InterfaceCarrier: "ethernet", Cost: 64}, {ID: 2, Device: device(2), Retiring: true}}, Devices: []localmesh.Manifest{{Device: device(1).UUID(), Name: "self", AdmittedUntil: now.Add(time.Minute), Agent: &localmesh.AgentMetadata{Version: "1.2.3"}}, {Device: device(2).UUID(), Name: "retired", AdmittedUntil: now}}}
	g := Direct(s)
	if links := g.Reports[s.Self].Links; len(links) != 1 || links[0].Transport != "ethernet" {
		t.Fatal(links)
	}
	if d := Details(s, now); len(d) != 1 || d[s.Self].AgentVersion != "1.2.3" {
		t.Fatal(d)
	}
}

// Compare each reconstructed graph with the producer's state after a
// randomized sequence of churn. Link IDs are local to each stream.
func TestWatchMatchesSnapshot(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	e, d := NewEncoder(tenant, meshid.Device{}, true), NewDecoder(tenant, meshid.Device{}, true)
	g := ring(12)
	for i := range 300 {
		src := device(rng.IntN(12))
		r := g.Reports[src]
		switch rng.IntN(5) {
		case 0:
			delete(g.Reports, src)
		case 1:
			r.Status = Status(rng.IntN(5))
			g.Reports[src] = r
		case 2:
			if len(r.Links) > 0 {
				r.Links = r.Links[1:]
				g.Reports[src] = r
			}
		case 3:
			if dst := device(rng.IntN(12)); dst != src {
				r.Links = append(r.Links, Link{ID: uint64(100 + i), Peer: dst, Transport: "ble", Cost: 4096})
				g.Reports[src] = r
			}
		case 4:
			g.Details[src] = Detail{Name: fmt.Sprint(i)}
		}
		f := encode(t, e, g)
		if f == nil {
			continue
		}
		got := replay(t, d, f)
		if !maps.EqualFunc(g.Reports, got.Reports, func(a, b Report) bool {
			if a.Status != b.Status || len(a.Links) != len(b.Links) {
				return false
			}
			counts := make(map[Link]int)
			for _, l := range a.Links {
				l.ID = 0
				counts[l]++
			}
			for _, l := range b.Links {
				l.ID = 0
				counts[l]--
				if counts[l] < 0 {
					return false
				}
			}
			return true
		}) {
			t.Fatal("graph diverged", i)
		}
		for key, v := range got.Details {
			if !reflect.DeepEqual(g.Details[key], v) {
				t.Fatalf("metadata diverged step %d: received %#v, expected %#v", i, v, g.Details[key])
			}
		}
	}
}

func TestVarintBoundary(t *testing.T) {
	for _, n := range []int{127, 128} {
		b, _ := proto.Marshal(&pb.TopologyFrame{DropLink: []uint32{uint32(n)}})
		if n == 127 && !bytes.Equal(b, []byte{8, 127}) || n == 128 && !bytes.Equal(b, []byte{8, 128, 1}) {
			t.Fatalf("%x", b)
		}
	}
}

func TestRejectedBaselineIsAtomic(t *testing.T) {
	d := NewDecoder(tenant, meshid.Device{}, true)
	valid := encode(t, NewEncoder(tenant, meshid.Device{}, true), ring(16))
	original := replay(t, d, valid)
	edits := []func(*pb.TopologyFrame){
		func(f *pb.TopologyFrame) { f.Rows[0] = 0 },
		func(f *pb.TopologyFrame) { f.Rows[1] = 15 },
		func(f *pb.TopologyFrame) { f.Rows[3] = 14 },
		func(f *pb.TopologyFrame) { f.Rows = f.Rows[:len(f.Rows)-1] },
		func(f *pb.TopologyFrame) { f.Rows = append(f.Rows, 1, 0) },
		func(f *pb.TopologyFrame) { f.SetCost = []uint32{1} },
		func(f *pb.TopologyFrame) { f.StaleAge = []uint32{1, 1} },
		func(f *pb.TopologyFrame) { f.Directory.Endpoints.DeviceUuids = f.Directory.Endpoints.DeviceUuids[1:] },
		func(f *pb.TopologyFrame) { f.Directory.Text = append(f.Directory.Text, f.Directory.Text[0]) },
		func(f *pb.TopologyFrame) { f.Directory.Initial[0].AddCaps = []uint32{0} },
	}
	for i, edit := range edits {
		bad := proto.Clone(valid).(*pb.TopologyFrame)
		edit(bad)
		if _, _, err := d.Apply(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("case %d: %v", i, err)
		}
		got, err := d.current.graph(true)
		if err != nil || !reflect.DeepEqual(got, original) {
			t.Fatal("baseline corrupted committed state", i)
		}
	}
	parts, err := Chunk(valid, 150)
	if err != nil || len(parts) < 2 {
		t.Fatal(err)
	}
	if _, done, err := d.Apply(parts[0]); err != nil || done {
		t.Fatal(err)
	}
	if _, _, err := d.Apply(&pb.TopologyFrame{SetCost: []uint32{0}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted interleaved delta", err)
	}
	got, err := d.current.graph(true)
	if err != nil || !reflect.DeepEqual(got, original) {
		t.Fatal("partial baseline corrupted committed state")
	}
}

func TestDirectBounds(t *testing.T) {
	src := device(0)
	d := NewDecoder(tenant, src, false)
	f := &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_COMPLETE, Rows: make([]uint32, 2*maxDirectLinks+3)}
	if _, _, err := d.Apply(f); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	if _, _, err := d.Apply(nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Chunk(f, 1); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
	g := Graph{Tenant: tenant, Reports: map[meshid.Device]Report{src: {Links: make([]Link, maxDirectLinks+1)}}}
	if _, err := NewEncoder(tenant, src, false).Encode(g); !errors.Is(err, ErrLimit) {
		t.Fatal(err)
	}
}

// A relay can lose its upstream after forwarding some of the snapshot.
// A new collector may serve either one complete baseline or a fresh
// chunked baseline on that same external subscription.
func TestHandoffDuringPublicSnapshot(t *testing.T) {
	for _, chunked := range []bool{false, true} {
		d := NewDecoder(meshid.Tenant{}, meshid.Device{}, true)
		first := replay(t, d, encode(t, NewEncoder(tenant, meshid.Device{}, true), ring(3)))
		start := encode(t, NewEncoder(tenant, meshid.Device{}, true), ring(32))
		interrupted, err := Chunk(start, 150)
		if err != nil || len(interrupted) < 3 {
			t.Fatalf("initial chunking: %v", err)
		}
		for _, part := range interrupted[:len(interrupted)-1] {
			if _, ready, err := d.Apply(part); err != nil || ready {
				t.Fatalf("partial baseline ready=%v: %v", ready, err)
			}
		}
		e := NewEncoder(tenant, meshid.Device{}, true)
		next := ring(8)
		f := encode(t, e, next)
		want := replay(t, NewDecoder(tenant, meshid.Device{}, true), f)
		parts := []*pb.TopologyFrame{f}
		if chunked {
			parts, err = Chunk(f, 150)
			if err != nil || len(parts) < 2 {
				t.Fatalf("replacement chunking: %v", err)
			}
		}
		for i, part := range parts {
			got, ready, err := d.Apply(part)
			if err != nil || ready != (i == len(parts)-1) {
				t.Fatalf("part %d ready=%v: %v", i, ready, err)
			}
			if ready {
				if !reflect.DeepEqual(got, want) {
					t.Fatal("discarded baseline mixed into replacement")
				}
			} else if g, err := d.current.graph(true); err != nil || !reflect.DeepEqual(g, first) {
				t.Fatal("premature replacement")
			}
		}
		next.Reports[device(0)].Links[0].Cost = 512
		if replay(t, d, encode(t, e, next)).Reports[device(0)].Links[0].Cost != 512 {
			t.Fatal("lost edit after handoff")
		}
	}
}

// A multipart snapshot must fit the same bounds as a unary response.
// Reject excess data while staging, before copying fields into the draft.
func TestRejectOversizedSnapshotBeforeEnd(t *testing.T) {
	begin := pb.TopologyFrame_SNAPSHOT_BEGIN
	more := pb.TopologyFrame_SNAPSHOT_CONTINUE
	for _, tc := range []struct {
		name          string
		d             *Decoder
		first, second *pb.TopologyFrame
		want          error
	}{
		{
			"direct links", NewDecoder(tenant, device(1), false),
			&pb.TopologyFrame{Snapshot: begin, Rows: make([]uint32, 2*maxDirectLinks+1)},
			&pb.TopologyFrame{Snapshot: more, Rows: []uint32{1}}, ErrLimit,
		},
		{
			"references", NewDecoder(tenant, meshid.Device{}, false),
			&pb.TopologyFrame{Snapshot: begin, Define: &refs.Definitions{DeviceUuids: make([]byte, 16*maxEndpoints)}},
			&pb.TopologyFrame{Snapshot: more, Define: &refs.Definitions{DeviceUuids: make([]byte, 16)}}, ErrLimit,
		},
		{
			"text", NewDecoder(tenant, meshid.Device{}, true),
			&pb.TopologyFrame{Snapshot: begin, Directory: &pb.Directory{TenantUuid: make([]byte, 16), Text: make([]string, maxTexts)}},
			&pb.TopologyFrame{Snapshot: more, Directory: &pb.Directory{Text: []string{"extra"}}}, ErrLimit,
		},
		{
			"interleaved edit", NewDecoder(tenant, meshid.Device{}, false),
			&pb.TopologyFrame{Snapshot: begin},
			&pb.TopologyFrame{Snapshot: more, SetCost: []uint32{1}}, ErrInvalid,
		},
		{
			"private metadata", NewDecoder(tenant, device(1), false),
			&pb.TopologyFrame{Snapshot: begin},
			&pb.TopologyFrame{Snapshot: more, Directory: &pb.Directory{}}, ErrInvalid,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, done, err := tc.d.Apply(tc.first); err != nil || done {
				t.Fatalf("begin: %v", err)
			}
			n := proto.Size(tc.d.pending)
			if _, _, err := tc.d.Apply(tc.second); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if proto.Size(tc.d.pending) != n {
				t.Fatal("invalid draft grew")
			}
		})
	}
}
