package meshtopology

import (
	"maps"
	"slices"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

type decoded struct {
	dir     directory
	reports map[meshid.Device]Report // status and age only
	slots   []slot
	nextID  uint64
	partial bool
}

func (s decoded) clone() decoded {
	s.dir = s.dir.clone()
	s.reports = maps.Clone(s.reports)
	s.slots = slices.Clone(s.slots)
	return s
}

// Decoder consumes one reliable, ordered stream. A caller must terminate
// the subscription after any decoding error. Incomplete snapshots are held
// separately until END and cannot overwrite the last committed graph.
type Decoder struct {
	direct        meshid.Device
	tenant        meshid.Tenant
	public        bool
	current       decoded
	pending       *pb.TopologyFrame
	pendingBytes  int
	pendingChunks int
}

// NewDecoder binds to the expected tenant. A public viewer without an
// existing tenant may pass the zero value to pin the first baseline.
func NewDecoder(tenant meshid.Tenant, direct meshid.Device, public bool) *Decoder {
	return &Decoder{tenant: tenant, direct: direct, public: public}
}

// Apply returns an independent graph when ready is true. A false result
// with no error means the receiver is awaiting more snapshot chunks.
func (d *Decoder) Apply(f *pb.TopologyFrame) (Graph, bool, error) {
	n := proto.Size(f)
	if n == 0 {
		return Graph{}, false, ErrInvalid
	}
	// A forwarding entry can lose its upstream between chunks. Only a
	// public baseline owns a fresh dictionary, so it may supersede an
	// incomplete one without replacing the last committed graph yet.
	if d.pending != nil && d.public && (f.Snapshot == pb.TopologyFrame_SNAPSHOT_BEGIN || f.Snapshot == pb.TopologyFrame_SNAPSHOT_COMPLETE) {
		d.discardPending()
	}
	if n > maxBytes-d.pendingBytes {
		return Graph{}, false, ErrLimit
	}
	if err := d.checkFrame(f); err != nil {
		return Graph{}, false, err
	}
	switch f.Snapshot {
	case pb.TopologyFrame_SNAPSHOT_BEGIN, pb.TopologyFrame_SNAPSHOT_CONTINUE, pb.TopologyFrame_SNAPSHOT_END:
		if f.Snapshot == pb.TopologyFrame_SNAPSHOT_BEGIN {
			if d.pending != nil {
				return Graph{}, false, ErrInvalid
			}
			d.pending = new(pb.TopologyFrame)
		} else if d.pending == nil || len(f.Directory.GetTenantUuid()) != 0 || f.Partial != nil {
			return Graph{}, false, ErrInvalid
		}
		d.pendingBytes += n
		d.pendingChunks++
		if d.pendingChunks > maxChunks {
			return Graph{}, false, ErrLimit
		}
		if err := mergeChunk(d.pending, f); err != nil {
			return Graph{}, false, err
		}
		if f.Snapshot != pb.TopologyFrame_SNAPSHOT_END {
			return Graph{}, false, nil
		}
		f = d.pending
		d.discardPending()
		f.Snapshot = pb.TopologyFrame_SNAPSHOT_COMPLETE
	case pb.TopologyFrame_SNAPSHOT_COMPLETE, pb.TopologyFrame_SNAPSHOT_DELTA:
		if d.pending != nil {
			return Graph{}, false, ErrInvalid
		}
	default:
		return Graph{}, false, ErrInvalid
	}
	graph, err := d.apply(f)
	return graph, err == nil, err
}

func (d *Decoder) discardPending() {
	d.pending = nil
	d.pendingBytes = 0
	d.pendingChunks = 0
}

// Check bounds before proto.Merge duplicates a potentially much larger
// in-memory representation. Apply the limits across the entire snapshot,
// including a reporter's retained, connection-scoped reference table.
func (d *Decoder) checkFrame(f *pb.TopologyFrame) error {
	if d.public && (d.direct.IsValid() || f.Define != nil) || !d.public && f.Directory != nil {
		return ErrInvalid
	}
	if f.Snapshot == pb.TopologyFrame_SNAPSHOT_DELTA {
		if d.direct.IsValid() && len(f.Add) > 2*maxDirectLinks {
			return ErrLimit
		}
		return nil
	}
	dir := f.Directory
	if len(f.DropLink)+len(f.SetCost)+len(f.SetExactCost)+len(f.SetStatus)+len(f.DropReporter)+len(f.Add) != 0 ||
		len(dir.GetPatches())+len(dir.GetLeave())+len(dir.GetRejoin()) != 0 {
		return ErrInvalid
	}
	rows, ages := 2*(maxLinks+maxEndpoints), 2*maxEndpoints
	if d.direct.IsValid() {
		rows, ages = 2*maxDirectLinks+1, 2
	}
	if len(d.pending.GetRows())+len(f.Rows) > rows || len(d.pending.GetStaleAge())+len(f.StaleAge) > ages {
		return ErrLimit
	}
	before, added := d.pending.GetDefine(), f.Define
	n := len(d.current.dir.devices.values)
	if d.public {
		prev := d.pending.GetDirectory()
		if len(prev.GetText())+len(dir.GetText()) > maxTexts || len(prev.GetInitial())+len(dir.GetInitial()) > maxEndpoints {
			return ErrLimit
		}
		before, added = prev.GetEndpoints(), dir.GetEndpoints()
		n = 0 // A viewer baseline starts its own table.
	}
	n += len(before.GetDeviceUuids())/16 + len(before.GetOperators()) + len(added.GetDeviceUuids())/16 + len(added.GetOperators())
	if n > maxEndpoints {
		return ErrLimit
	}
	return nil
}

func (d *Decoder) apply(f *pb.TopologyFrame) (Graph, error) {
	baseline := f.Snapshot == pb.TopologyFrame_SNAPSHOT_COMPLETE
	if !baseline && (d.current.reports == nil || len(f.Rows)+len(f.StaleAge) > 0) {
		return Graph{}, ErrInvalid
	}
	tenant := d.tenant
	var next decoded
	if baseline {
		if d.public {
			b := f.Directory.GetTenantUuid()
			if len(b) != 16 {
				return Graph{}, ErrInvalid
			}
			value, err := meshid.ParseTenant(uuid.UUID(b).String())
			if err != nil || tenant.IsValid() && tenant != value {
				return Graph{}, ErrInvalid
			}
			tenant = value
		}
		if !tenant.IsValid() || d.direct.IsValid() && d.direct.Tenant() != tenant {
			return Graph{}, ErrInvalid
		}
		next = decoded{dir: newDirectory(tenant), reports: make(map[meshid.Device]Report)}
		if !d.public && d.current.reports != nil {
			next.dir = d.current.dir.clone()
			next.nextID = d.current.nextID
		}
	} else {
		next = d.current.clone()
	}
	if f.Partial != nil {
		next.partial = *f.Partial
	}
	if err := next.dir.define(f.Define); err != nil {
		return Graph{}, err
	}
	if err := next.dir.apply(f.Directory, baseline); err != nil {
		return Graph{}, err
	}
	if d.direct.IsValid() && next.dir.devices.ids[d.direct] != 0 {
		return Graph{}, ErrInvalid
	}
	if baseline {
		if err := next.snapshot(f, d.direct); err != nil {
			return Graph{}, err
		}
	} else if err := next.delta(f, d.direct); err != nil {
		return Graph{}, err
	}
	if d.direct.IsValid() && len(next.slots) > maxDirectLinks {
		return Graph{}, ErrLimit
	}
	out, err := next.graph(d.public)
	if err != nil {
		return Graph{}, err
	}
	d.tenant, d.current = tenant, next
	return out, nil
}

func (s *decoded) graph(public bool) (Graph, error) {
	g := Graph{Tenant: s.dir.tenant, Reports: maps.Clone(s.reports), Partial: s.partial}
	if public {
		g.Details = make(map[meshid.Device]Detail, len(s.dir.visible))
		for dev := range s.dir.visible {
			detail := s.dir.detail[dev]
			detail.Caps = slices.Clone(detail.Caps)
			g.Details[dev] = detail
		}
	}
	for src := range g.Reports {
		if public && !s.dir.visible[src] {
			return Graph{}, ErrInvalid
		}
	}
	for _, entry := range s.slots {
		if !entry.source.IsValid() {
			continue
		}
		r, ok := g.Reports[entry.source]
		if !ok || public && !s.dir.visible[entry.link.Peer] {
			return Graph{}, ErrInvalid
		}
		r.Links = append(r.Links, entry.link)
		g.Reports[entry.source] = r
	}
	return g, nil
}

func (s *decoded) source(id uint32, direct meshid.Device) (meshid.Device, bool) {
	if direct.IsValid() {
		return direct, id == 0
	}
	return s.dir.devices.get(id)
}

func (s *decoded) addLink(cursor *int, src meshid.Device, dst, desc uint32) error {
	peer, ok := s.dir.devices.get(dst)
	if !ok || peer == src {
		return ErrInvalid
	}
	s.nextID++
	l, err := decodeLink(s.nextID, peer, desc)
	if err != nil {
		return err
	}
	return allocate(&s.slots, cursor, slot{src, l})
}

func (s *decoded) snapshot(f *pb.TopologyFrame, direct meshid.Device) error {
	cursor := 0
	for rows := f.Rows; len(rows) > 0; {
		var ref uint32
		if !direct.IsValid() {
			ref, rows = rows[0], rows[1:]
		}
		src, ok := s.source(ref, direct)
		if !ok || len(rows) == 0 {
			return ErrInvalid
		}
		if _, dup := s.reports[src]; dup {
			return ErrInvalid
		}
		count, status := rows[0]/8, Status(rows[0]%8)
		rows = rows[1:]
		if count > uint32(len(rows)/2) || status > Truncated {
			return ErrInvalid
		}
		s.reports[src] = Report{Status: status}
		for range count {
			if err := s.addLink(&cursor, src, rows[0], rows[1]); err != nil {
				return err
			}
			rows = rows[2:]
		}
	}
	if direct.IsValid() && len(s.reports) != 1 {
		return ErrInvalid
	}
	if len(f.StaleAge)%2 != 0 {
		return ErrInvalid
	}
	for age := f.StaleAge; len(age) > 0; age = age[2:] {
		src, ok := s.source(age[0], direct)
		r := s.reports[src]
		if !ok || r.Status != Stale || r.StaleAge != 0 || age[1] == 0 {
			return ErrInvalid
		}
		r.StaleAge = age[1]
		s.reports[src] = r
	}
	return nil
}

func (s *decoded) delta(f *pb.TopologyFrame, direct meshid.Device) error {
	sources := make(map[meshid.Device]bool)
	for _, id := range f.DropReporter {
		src, ok := s.dir.devices.get(id)
		if _, found := s.reports[src]; !ok || !found || direct.IsValid() {
			return ErrInvalid
		}
		sources[src] = true
		delete(s.reports, src)
	}
	if len(sources) > 0 {
		for i, entry := range s.slots {
			if sources[entry.source] {
				s.slots[i] = slot{}
			}
		}
	}
	for _, id := range f.DropLink {
		if id == 0 || id > uint32(len(s.slots)) || !s.slots[id-1].source.IsValid() {
			return ErrInvalid
		}
		s.slots[id-1] = slot{}
	}
	for _, v := range f.SetStatus {
		src, ok := s.source(v/8, direct)
		status := Status(v % 8)
		if !ok || sources[src] || status > Truncated {
			return ErrInvalid
		}
		s.reports[src] = Report{Status: status}
		sources[src] = true
	}
	edited := make(map[uint32]bool)
	setCost := func(index uint32, cost uint16) error {
		if index >= uint32(len(s.slots)) || !s.slots[index].source.IsValid() || edited[index] || cost == 0 || cost == 65535 {
			return ErrInvalid
		}
		edited[index] = true
		s.slots[index].link.Cost = cost
		return nil
	}
	for _, v := range f.SetCost {
		if v%8 >= uint32(len(costs)) {
			return ErrInvalid
		}
		if err := setCost(v/8, costs[v%8]); err != nil {
			return err
		}
	}
	for _, v := range f.SetExactCost {
		if err := setCost(v>>16, uint16(v)); err != nil {
			return err
		}
	}
	cursor := 0
	for add := f.Add; len(add) > 0; {
		var id uint32
		if !direct.IsValid() {
			id, add = add[0], add[1:]
		}
		src, ok := s.source(id, direct)
		if _, found := s.reports[src]; !ok || !found || len(add) < 2 {
			return ErrInvalid
		}
		if err := s.addLink(&cursor, src, add[0], add[1]); err != nil {
			return err
		}
		add = add[2:]
	}
	return nil
}
