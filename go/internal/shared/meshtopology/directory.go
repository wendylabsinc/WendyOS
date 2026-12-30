package meshtopology

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	refs "github.com/wendylabsinc/wendy/go/proto/gen/meshrefspb/v1"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/meshtopologypb/v1"
	"google.golang.org/protobuf/proto"
)

// Index 0 is reserved. A new endpoint can be added at most once, even if
// its links disappear and later reappear on the same connection.
type table[T comparable] struct {
	values []T
	ids    map[T]uint32
}

func newTable[T comparable]() table[T] {
	return table[T]{ids: make(map[T]uint32)}
}

func (t *table[T]) add(value T) {
	t.values = append(t.values, value)
	t.ids[value] = uint32(len(t.values))
}

func (t table[T]) get(id uint32) (T, bool) {
	if id == 0 || id > uint32(len(t.values)) {
		var zero T
		return zero, false
	}
	return t.values[id-1], true
}

func (t table[T]) clone() table[T] {
	return table[T]{values: slices.Clone(t.values), ids: maps.Clone(t.ids)}
}

type directory struct {
	tenant  meshid.Tenant
	devices table[meshid.Device]
	text    table[string]
	detail  map[meshid.Device]Detail
	visible map[meshid.Device]bool
	bytes   int
}

func newDirectory(tenant meshid.Tenant) directory {
	return directory{tenant: tenant, devices: newTable[meshid.Device](), text: newTable[string](), detail: make(map[meshid.Device]Detail), visible: make(map[meshid.Device]bool)}
}

func (d directory) clone() directory {
	d.devices = d.devices.clone()
	d.text = d.text.clone()
	d.detail = maps.Clone(d.detail)
	d.visible = maps.Clone(d.visible)
	return d
}

func (d *directory) checkLimit() error {
	if d.bytes > maxBytes || len(d.devices.values) > maxEndpoints || len(d.text.values) > maxTexts {
		return ErrLimit
	}
	return nil
}

func (d *directory) operatorPrefix() string {
	return "spiffe://wendy.sh/tenant/" + d.tenant.String() + "/operator/"
}

func (d *directory) define(batch *refs.Definitions) error {
	if batch == nil {
		return nil
	}
	if len(batch.DeviceUuids)%16 != 0 {
		return ErrInvalid
	}
	if len(d.devices.values)+len(batch.DeviceUuids)/16+len(batch.Operators) > maxEndpoints {
		return ErrLimit
	}
	d.bytes += proto.Size(batch)
	for b := batch.DeviceUuids; len(b) > 0; b = b[16:] {
		dev := meshid.NewDevice(d.tenant, uuid.UUID(b))
		if d.devices.ids[dev] != 0 {
			return ErrInvalid
		}
		d.devices.add(dev)
	}
	for _, op := range batch.Operators {
		if op == nil || len(op.InstallationUuid) != 16 {
			return ErrInvalid
		}
		dev, err := meshid.PeerFromPrincipal(d.operatorPrefix() + op.PrincipalSuffix)
		if err != nil || !dev.IsOperator() {
			return ErrInvalid
		}
		dev, err = dev.WithInstance(uuid.UUID(op.InstallationUuid))
		if err != nil || d.devices.ids[dev] != 0 {
			return ErrInvalid
		}
		d.devices.add(dev)
	}
	return d.checkLimit()
}

// textFields and bindings are parallel lists of the public scalar metadata.
func textFields(d *Detail) [7]*string {
	return [7]*string{&d.Name, &d.Platform, &d.AgentVersion, &d.OS, &d.OSVersion, &d.DeviceType, &d.CPUArchitecture}
}

func bindings(d *pb.Detail) [7]**uint32 {
	return [7]**uint32{&d.Name, &d.Platform, &d.AgentVersion, &d.Os, &d.OsVersion, &d.DeviceType, &d.CpuArchitecture}
}

func (d *directory) changeDetail(device meshid.Device, patch *pb.Detail) error {
	if patch == nil {
		return ErrInvalid
	}
	next := d.detail[device]
	fields := textFields(&next)
	for i, p := range bindings(patch) {
		if *p == nil {
			continue
		}
		value, ok := d.text.get(**p)
		if **p != 0 && !ok {
			return ErrInvalid
		}
		*fields[i] = value
	}
	if patch.Unavailable != nil {
		next.Unavailable = *patch.Unavailable
	}
	if len(patch.RemoveCaps)+len(patch.AddCaps) > 0 {
		if len(patch.RemoveCaps) > 16 || len(patch.AddCaps) > 16 {
			return ErrInvalid
		}
		next.Caps = slices.Clone(next.Caps)
		for _, id := range patch.RemoveCaps {
			value, ok := d.text.get(id)
			index := slices.Index(next.Caps, value)
			if !ok || index < 0 {
				return ErrInvalid
			}
			next.Caps = slices.Delete(next.Caps, index, index+1)
		}
		for _, id := range patch.AddCaps {
			value, ok := d.text.get(id)
			if !ok || len(value) > 64 || slices.Contains(next.Caps, value) || slices.Contains(patch.RemoveCaps, id) || len(next.Caps) >= 16 {
				return ErrInvalid
			}
			next.Caps = append(next.Caps, value)
		}
		slices.Sort(next.Caps)
		if len(next.Caps) == 0 {
			next.Caps = nil
		}
	}
	d.detail[device] = next
	return nil
}

func (d *directory) apply(p *pb.Directory, baseline bool) error {
	if p == nil {
		return nil
	}
	if !baseline && len(p.TenantUuid) > 0 || baseline && len(p.Leave)+len(p.Rejoin)+len(p.Patches) > 0 {
		return ErrInvalid
	}
	before := len(d.devices.values)
	if err := d.define(p.Endpoints); err != nil {
		return err
	}
	if len(p.Initial) != len(d.devices.values)-before {
		return ErrInvalid
	}
	for _, s := range p.Text {
		if len(s) == 0 || len(s) > 255 || !utf8.ValidString(s) || d.text.ids[s] != 0 {
			return ErrInvalid
		}
		d.bytes += len(s)
		d.text.add(s)
		if err := d.checkLimit(); err != nil {
			return err
		}
	}
	for i, m := range p.Initial {
		dev := d.devices.values[before+i]
		d.visible[dev] = true
		if err := d.changeDetail(dev, m); err != nil {
			return err
		}
	}
	rejoined := make(map[uint32]bool)
	for _, id := range p.Rejoin {
		dev, ok := d.devices.get(id)
		if !ok || d.visible[dev] {
			return ErrInvalid
		}
		d.visible[dev] = true
		rejoined[id] = true
	}
	for _, id := range p.Leave {
		dev, ok := d.devices.get(id)
		if !ok || id > uint32(before) || !d.visible[dev] || rejoined[id] {
			return ErrInvalid
		}
		delete(d.visible, dev)
	}
	patched := make(map[uint32]bool)
	for _, patch := range p.Patches {
		id := patch.GetEndpoint()
		dev, ok := d.devices.get(id)
		if !ok || id > uint32(before) || !d.visible[dev] || patched[id] {
			return ErrInvalid
		}
		patched[id] = true
		if err := d.changeDetail(dev, patch.Changed); err != nil {
			return err
		}
	}
	return nil
}

func (d *directory) encodeDetail(changes *pb.Directory, old, next Detail) (*pb.Detail, error) {
	var err error
	intern := func(s string) uint32 {
		if s == "" {
			return 0
		}
		if id := d.text.ids[s]; id != 0 {
			return id
		}
		if len(s) > 255 || !utf8.ValidString(s) {
			err = ErrInvalid
			return 0
		}
		d.bytes += len(s)
		changes.Text = append(changes.Text, s)
		d.text.add(s)
		return d.text.ids[s]
	}
	patch := new(pb.Detail)
	before, after := textFields(&old), textFields(&next)
	for i, p := range bindings(patch) {
		if *before[i] != *after[i] {
			*p = proto.Uint32(intern(*after[i]))
		}
	}
	if old.Unavailable != next.Unavailable {
		patch.Unavailable = proto.Bool(next.Unavailable)
	}
	for _, c := range old.Caps {
		if !slices.Contains(next.Caps, c) {
			patch.RemoveCaps = append(patch.RemoveCaps, intern(c))
		}
	}
	for i, c := range next.Caps {
		if len(c) == 0 || len(c) > 64 || i > 0 && next.Caps[i-1] == c {
			return nil, ErrInvalid
		}
		if !slices.Contains(old.Caps, c) {
			patch.AddCaps = append(patch.AddCaps, intern(c))
		}
	}
	if err != nil {
		return nil, err
	}
	return patch, d.checkLimit()
}

// encode iterates in identity order so slot numbering and table insertion
// order are independent of Go map iteration.
func (d *directory) encode(f *pb.TopologyFrame, g Graph, public bool, active map[meshid.Device]bool) error {
	p := new(pb.Directory)
	if public && f.Snapshot == pb.TopologyFrame_SNAPSHOT_COMPLETE {
		id := d.tenant.UUID()
		p.TenantUuid = id[:]
	}
	devices := slices.SortedFunc(maps.Keys(active), meshid.Compare)
	defs := new(refs.Definitions)
	for _, dev := range devices {
		if !dev.IsValid() || dev.Tenant() != d.tenant {
			return ErrInvalid
		}
		ref := d.devices.ids[dev]
		if ref == 0 {
			id := dev.UUID()
			if dev.IsOperator() {
				if id == uuid.Nil {
					return ErrInvalid
				}
				suffix := strings.TrimPrefix(dev.Principal(), d.operatorPrefix())
				defs.Operators = append(defs.Operators, &refs.Operator{PrincipalSuffix: suffix, InstallationUuid: id[:]})
			} else {
				defs.DeviceUuids = append(defs.DeviceUuids, id[:]...)
			}
			d.devices.add(dev)
		}
		if !public {
			continue
		}
		next, ok := g.Details[dev]
		if !ok {
			next.Unavailable = true
		}
		if len(next.Caps) > 16 {
			return ErrInvalid
		}
		next.Caps = slices.Clone(next.Caps)
		slices.Sort(next.Caps)
		patch, err := d.encodeDetail(p, d.detail[dev], next)
		if err != nil {
			return err
		}
		d.detail[dev] = next
		if ref == 0 {
			p.Initial = append(p.Initial, patch)
		} else {
			if !d.visible[dev] {
				p.Rejoin = append(p.Rejoin, ref)
			}
			if proto.Size(patch) > 0 {
				p.Patches = append(p.Patches, &pb.DetailPatch{Endpoint: ref, Changed: patch})
			}
		}
	}
	if size := proto.Size(defs); size > 0 {
		d.bytes += size
		if public {
			p.Endpoints = defs
		} else {
			f.Define = defs
		}
	}
	if public {
		for dev := range d.visible {
			if !active[dev] {
				p.Leave = append(p.Leave, d.devices.ids[dev])
			}
		}
		slices.Sort(p.Leave)
		d.visible = active
		if proto.Size(p) > 0 {
			f.Directory = p
		}
	}
	return d.checkLimit()
}
