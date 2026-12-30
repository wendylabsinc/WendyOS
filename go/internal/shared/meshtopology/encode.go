package meshtopology

import (
	"cmp"
	"maps"
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

type slot struct {
	source meshid.Device
	link   Link
}

// A monotonically advancing cursor finds the next vacant slot. Process all
// removals first, so N additions require only one pass over the slots.
func allocate(slots *[]slot, cursor *int, s slot) error {
	for *cursor < len(*slots) && (*slots)[*cursor].source.IsValid() {
		*cursor++
	}
	if *cursor >= maxLinks {
		return ErrLimit
	}
	if *cursor == len(*slots) {
		*slots = append(*slots, s)
	} else {
		(*slots)[*cursor] = s
	}
	*cursor++
	return nil
}

type linkID struct {
	source meshid.Device
	id     uint64
}

// Encoder owns one ordered stream. Stop using the encoder on any failed
// send, since the receiver may no longer have the same slot assignment.
type Encoder struct {
	direct   meshid.Device
	public   bool
	dir      directory
	statuses map[meshid.Device]Status
	slots    []slot
	partial  bool
}

// NewEncoder selects a links-only direct stream when direct is set and a
// component graph otherwise. Public graphs always start self-contained.
func NewEncoder(tenant meshid.Tenant, direct meshid.Device, public bool) *Encoder {
	return &Encoder{direct: direct, public: public, dir: newDirectory(tenant)}
}

// Encode returns a snapshot on first use, then only changed fields. A nil
// frame means there is nothing to send. The caller retains ownership of g.
func (e *Encoder) Encode(g Graph) (*pb.TopologyFrame, error) {
	if !e.dir.tenant.IsValid() || g.Tenant != e.dir.tenant {
		return nil, ErrInvalid
	}
	if e.direct.IsValid() && (e.public || len(g.Reports) != 1 || e.direct.Tenant() != g.Tenant) {
		return nil, ErrInvalid
	}
	if len(g.Reports) > maxEndpoints {
		return nil, ErrLimit
	}
	active := make(map[meshid.Device]bool)
	links := make(map[linkID]Link)
	statuses := make(map[meshid.Device]Status, len(g.Reports))
	for src, r := range g.Reports {
		if !src.IsValid() || src.Tenant() != g.Tenant || r.Status > Truncated {
			return nil, ErrInvalid
		}
		if e.direct.IsValid() {
			if len(r.Links) > maxDirectLinks {
				return nil, ErrLimit
			}
			if src != e.direct {
				return nil, ErrInvalid
			}
		} else {
			active[src] = true
		}
		statuses[src] = r.Status
		for _, l := range r.Links {
			key := linkID{src, l.ID}
			if _, dup := links[key]; dup || l.Peer == src || l.Cost == 0 || l.Cost == 65535 {
				return nil, ErrInvalid
			}
			links[key] = l
			active[l.Peer] = true
			if len(links) > maxLinks {
				return nil, ErrLimit
			}
		}
	}
	if len(active) > maxEndpoints {
		return nil, ErrLimit
	}
	f := new(pb.TopologyFrame)
	if e.statuses == nil {
		f.Snapshot = pb.TopologyFrame_SNAPSHOT_COMPLETE
	}
	if g.Partial != e.partial {
		f.Partial = proto.Bool(g.Partial)
	}
	dir := e.dir.clone()
	if err := dir.encode(f, g, e.public, active); err != nil {
		return nil, err
	}

	slots := slices.Clone(e.slots)
	for i, s := range slots {
		if !s.source.IsValid() {
			continue
		}
		if _, ok := statuses[s.source]; !ok {
			slots[i] = slot{} // drop_reporter already removes its links
			continue
		}
		key := linkID{s.source, s.link.ID}
		l, ok := links[key]
		if !ok || s.link.Peer != l.Peer || s.link.Transport != l.Transport {
			f.DropLink = append(f.DropLink, uint32(i+1))
			slots[i] = slot{}
			continue
		}
		if s.link.Cost != l.Cost {
			if code := costCode(l.Cost); code < 7 {
				f.SetCost = append(f.SetCost, uint32(i)*8+code)
			} else {
				f.SetExactCost = append(f.SetExactCost, uint32(i)<<16|uint32(l.Cost))
			}
			slots[i].link.Cost = l.Cost
		}
		delete(links, key)
	}
	for src := range e.statuses {
		if _, ok := statuses[src]; !ok {
			f.DropReporter = append(f.DropReporter, dir.devices.ids[src])
		}
	}
	slices.Sort(f.DropReporter)
	cursor := 0
	for _, src := range slices.SortedFunc(maps.Keys(g.Reports), meshid.Compare) {
		r := g.Reports[src]
		id := dir.devices.ids[src]
		if e.statuses == nil {
			if !e.direct.IsValid() {
				f.Rows = append(f.Rows, id)
			}
			f.Rows = append(f.Rows, uint32(len(r.Links))*8+uint32(r.Status))
			if r.Status == Stale && r.StaleAge != 0 {
				f.StaleAge = append(f.StaleAge, id, r.StaleAge)
			}
		} else if status, ok := e.statuses[src]; !ok || status != r.Status {
			f.SetStatus = append(f.SetStatus, id*8+uint32(r.Status))
		}
		if len(links) == 0 {
			continue
		}
		ordered := slices.Clone(r.Links)
		slices.SortFunc(ordered, func(a, b Link) int { return cmp.Compare(a.ID, b.ID) })
		for _, l := range ordered {
			if _, ok := links[linkID{src, l.ID}]; !ok {
				continue
			}
			if err := allocate(&slots, &cursor, slot{src, l}); err != nil {
				return nil, err
			}
			dst, desc := dir.devices.ids[l.Peer], descriptor(l)
			if e.statuses == nil {
				f.Rows = append(f.Rows, dst, desc)
			} else {
				if !e.direct.IsValid() {
					f.Add = append(f.Add, id)
				}
				f.Add = append(f.Add, dst, desc)
			}
		}
	}
	if n := proto.Size(f); n == 0 {
		return nil, nil
	} else if n > maxBytes {
		return nil, ErrLimit
	}
	e.dir, e.statuses, e.slots, e.partial = dir, statuses, slots, g.Partial
	return f, nil
}
