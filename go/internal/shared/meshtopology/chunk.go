package meshtopology

import (
	refs "github.com/wendylabsinc/wendy/go/proto/gen/meshrefspb/v1"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

const maxChunks = 8192

// proto.Merge concatenates repeated fields but overwrites scalar byte strings.
// Device UUIDs are a packed list carried in one such byte string. Keep their
// original order, including when a chunk contains several definitions.
func mergeChunk(dst, part *pb.TopologyFrame) error {
	var old, added *refs.Definitions
	if part.Directory != nil {
		old, added = dst.Directory.GetEndpoints(), part.Directory.Endpoints
	} else {
		old, added = dst.Define, part.Define
	}
	ids := added.GetDeviceUuids()
	if len(ids)%16 != 0 || len(ids) > 0 && len(old.GetOperators()) > 0 {
		return ErrInvalid
	}
	prev := old.GetDeviceUuids()
	if len(prev) > 0 && len(ids) > 0 {
		old.DeviceUuids = nil
	}
	proto.Merge(dst, part)
	if len(prev) > 0 && len(ids) > 0 {
		old.DeviceUuids = append(prev, ids...)
	}
	return nil
}

// Chunk splits a complete baseline without splitting a row, text or
// endpoint. Definitions precede their first use. Ordinary deltas must fit
// one message. Never silently truncate or split an atomic set of edits.
func Chunk(f *pb.TopologyFrame, maxSize int) ([]*pb.TopologyFrame, error) {
	if f == nil {
		return nil, ErrInvalid
	}
	if n := proto.Size(f); n > maxBytes {
		return nil, ErrLimit
	} else if n <= maxSize {
		return []*pb.TopologyFrame{f}, nil
	}
	if f.Snapshot != pb.TopologyFrame_SNAPSHOT_COMPLETE {
		return nil, ErrLimit
	}
	if len(f.DropLink)+len(f.SetCost)+len(f.SetExactCost)+len(f.SetStatus)+len(f.DropReporter)+len(f.Add)+len(f.StaleAge)%2 > 0 {
		return nil, ErrInvalid
	}
	current := &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_BEGIN, Partial: f.Partial}
	defs := f.Define
	public := f.Directory != nil
	if public {
		d := f.Directory
		if defs != nil || len(d.Patches)+len(d.Leave)+len(d.Rejoin) > 0 {
			return nil, ErrInvalid
		}
		defs = d.Endpoints
		current.Directory = &pb.Directory{TenantUuid: d.TenantUuid}
	}
	if len(defs.GetDeviceUuids())%16 != 0 || public && len(f.Directory.Initial) != len(defs.GetDeviceUuids())/16+len(defs.GetOperators()) {
		return nil, ErrInvalid
	}
	var parts []*pb.TopologyFrame
	used, total := proto.Size(current), 0
	if used > maxSize {
		return nil, ErrLimit
	}
	push := func(item *pb.TopologyFrame) error {
		// The sum of separately encoded fields overestimates packed length.
		n := proto.Size(item)
		if used+n > maxSize {
			if len(parts) >= maxChunks-1 {
				return ErrLimit
			}
			total += proto.Size(current)
			parts = append(parts, current)
			current = &pb.TopologyFrame{Snapshot: pb.TopologyFrame_SNAPSHOT_CONTINUE}
			used = proto.Size(current)
			if used+n > maxSize {
				return ErrLimit
			}
		}
		if err := mergeChunk(current, item); err != nil {
			return err
		}
		used += n
		return nil
	}
	for _, s := range f.Directory.GetText() {
		if err := push(&pb.TopologyFrame{Directory: &pb.Directory{Text: []string{s}}}); err != nil {
			return nil, err
		}
	}
	addDef := func(i int, batch *refs.Definitions) error {
		if public {
			return push(&pb.TopologyFrame{Directory: &pb.Directory{Endpoints: batch, Initial: f.Directory.Initial[i : i+1]}})
		}
		return push(&pb.TopologyFrame{Define: batch})
	}
	for i := 0; i < len(defs.GetDeviceUuids()); i += 16 {
		if err := addDef(i/16, &refs.Definitions{DeviceUuids: defs.DeviceUuids[i : i+16]}); err != nil {
			return nil, err
		}
	}
	for i, op := range defs.GetOperators() {
		if err := addDef(len(defs.DeviceUuids)/16+i, &refs.Definitions{Operators: []*refs.Operator{op}}); err != nil {
			return nil, err
		}
	}
	// A single direct observation omits the source. Aggregate rows always
	// contain an even number of words.
	if len(f.Rows)%2 != 0 {
		if public || uint32(len(f.Rows)/2) != f.Rows[0]/8 {
			return nil, ErrInvalid
		}
		if err := push(&pb.TopologyFrame{Rows: f.Rows}); err != nil {
			return nil, err
		}
	} else {
		for rows := f.Rows; len(rows) > 0; {
			count := rows[1] / 8
			if count > uint32((len(rows)-2)/2) {
				return nil, ErrInvalid
			}
			n := 2 + int(count)*2
			if err := push(&pb.TopologyFrame{Rows: rows[:n]}); err != nil {
				return nil, err
			}
			rows = rows[n:]
		}
	}
	for age := f.StaleAge; len(age) > 0; age = age[2:] {
		if err := push(&pb.TopologyFrame{StaleAge: age[:2]}); err != nil {
			return nil, err
		}
	}
	current.Snapshot = pb.TopologyFrame_SNAPSHOT_END
	if total+proto.Size(current) > maxBytes {
		return nil, ErrLimit
	}
	return append(parts, current), nil
}
