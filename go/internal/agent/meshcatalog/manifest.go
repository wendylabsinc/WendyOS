package meshcatalog

import (
	"errors"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func (c *Catalog) manifestChange(r Record) (Record, error) {
	// mutation is held by the caller. Build and validate a complete replacement
	// before adopting intent, so an oversized update keeps the previous set.
	next := make(map[Key]localmesh.ManifestService, len(c.manifestOwn)+1)
	for k, v := range c.manifestOwn {
		next[k] = v
	}
	if r.Withdraw {
		delete(next, r.Key)
	} else {
		next[r.Key] = localmesh.ManifestService{Mesh: r.Key.Mesh, AppID: r.Key.AppID, ServiceID: r.Key.ServiceID,
			Type: r.Type, Instance: r.Instance, Port: r.HostPort, TXT: slices.Clone(r.TXT)}
	}
	keys := make([]Key, 0, len(next))
	for k := range next {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return lessKey(keys[i], keys[j]) })
	services := make([]localmesh.ManifestService, 0, len(keys))
	for _, k := range keys {
		services = append(services, next[k])
	}
	if reflect.DeepEqual(next, c.manifestOwn) {
		return r, nil
	}
	if err := c.manifestPublish(services); err != nil {
		return Record{}, err
	}
	c.manifestOwn = next
	return r, nil
}

func (c *Catalog) manifestRecords(now time.Time) []Record {
	view := c.manifestSnapshot()
	var out []Record
	for _, m := range view.Devices {
		if m.Withdraw || m.LeaseRemaining(now) <= 0 {
			continue
		}
		device := meshid.NewDevice(view.Self.Tenant(), m.Device)
		until := m.LeaseDeadline()
		if view.RouteProofs != nil && device != c.device {
			until = manifestRouteDeadline(view, m, device, now)
			if until.IsZero() {
				continue
			}
		}
		for _, service := range m.Services {
			if service.Mesh != c.mesh {
				continue
			}
			r := Record{Version: 1, Key: Key{service.Mesh, device.Principal(), service.AppID, service.ServiceID},
				Generation: m.Revision, Issued: m.Issued, Expires: m.Expires, AdmittedUntil: until,
				Type: service.Type, Instance: service.Instance, HostPort: service.Port, TXT: slices.Clone(service.TXT)}
			// Manifest admission and Record.Validate are separate checks. A remote
			// record only the latter rejects is skipped, so it cannot fail every
			// consumer's projection. This device's own records were validated by
			// Publish and are kept: an invalid one is a local bug and stays loud.
			if device != c.device && r.Validate(now) != nil {
				continue
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return lessKey(out[i].Key, out[j].Key) })
	return out
}

// NewManifestCatalog retains local publication intent only. Remote service state
// is derived from the authenticated router directory, never a second blob cache.
func NewManifestCatalog(mesh string, device meshid.Device, authorize AuthorizePublication,
	publish func([]localmesh.ManifestService) error, snapshot func() localmesh.NodeSnapshot) (*Catalog, error) {
	if !labelPattern.MatchString(mesh) || !device.IsValid() || authorize == nil || publish == nil || snapshot == nil {
		return nil, errors.New("invalid manifest catalogue configuration")
	}
	return &Catalog{mesh: mesh, device: device, principal: device.Principal(), authorize: authorize,
		manifestPublish: publish, manifestSnapshot: snapshot, manifestOwn: make(map[Key]localmesh.ManifestService)}, nil
}
