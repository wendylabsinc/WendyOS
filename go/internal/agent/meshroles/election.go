// Package meshroles reconciles best-effort singleton workers within a reachable
// component. A role is neither a grant of authority nor an exclusive lock.
package meshroles

import (
	"bytes"
	"crypto/sha256"
	"net/netip"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Reachable projects one coherent Node snapshot. Only current device
// announcements, including our own, backed by live authorized origins count.
// A retained route during sequence handoff has its own shorter proof deadline.
func Reachable(view localmesh.NodeSnapshot, now time.Time) map[meshid.Device]localmesh.Manifest {
	live := make(map[meshid.Device]localmesh.Manifest)
	if !view.Self.IsValid() {
		return live
	}
	installed := make(map[babel.Route]bool, len(view.ForwardingRoutes))
	for _, r := range view.ForwardingRoutes {
		installed[r] = true
	}
	forwarding := make(map[netip.Prefix]string, len(view.Routes))
	for _, r := range view.Routes {
		if r.Local || r.Unreachable || r.Metric == babel.Infinity || !installed[r] {
			continue
		}
		origin := localmesh.RouteOrigin{Prefix: r.Prefix, RouterID: r.RouterID, Seqno: r.Seqno}
		proof := view.RouteProofs[origin]
		if view.RouteAuthorizations[origin] && proof.Deadline.After(now) {
			forwarding[r.Prefix] = proof.Principal
		}
	}
	for _, m := range view.Devices {
		if m.Owner != nil || m.Withdraw || m.Route == nil || !m.LeaseDeadline().After(now) || !view.RouteAuthorizations[*m.Route] {
			continue
		}
		d := meshid.NewDevice(view.Self.Tenant(), m.Device)
		prefix := netip.PrefixFrom(d.MeshAddress(), 128)
		principal := d.Principal()
		proof := view.RouteProofs[*m.Route]
		if m.Route.Prefix != prefix || proof.Principal != principal || !proof.Deadline.After(now) {
			continue
		}
		if d == view.Self || forwarding[prefix] == principal {
			live[d] = m
		}
	}
	return live
}

// Vacancy order is stable across platforms and independent of path metrics,
// observation order, membership changes and device key renewal.
func score(role string, device meshid.Device) [32]byte {
	tenant, id := device.Tenant().UUID(), device.UUID()
	h := sha256.New()
	h.Write([]byte("wendy-role-v1\x00"))
	h.Write(tenant[:])
	h.Write([]byte(role))
	h.Write([]byte{0})
	h.Write(id[:])
	var result [32]byte
	h.Sum(result[:0])
	return result
}

func preferred(role string, a, b meshid.Device) bool {
	aScore, bScore := score(role, a), score(role, b)
	if aScore == bScore {
		return meshid.Compare(a, b) > 0
	}
	return bytes.Compare(aScore[:], bScore[:]) > 0
}

// View reports the current binding or, during the loss grace period, the
// previous binding with Reachable false. Contested means other claims exist.
type View struct {
	Holder    meshid.Device
	Run       uint64
	Reachable bool
	Contested bool
}

// Resolve keeps a previously selected claimant during a merge. A worker itself
// always retains its own binding until it has independently confirmed a winner.
func resolve(role string, previous View, holders map[meshid.Device]uint64, self meshid.Device) View {
	if len(holders) == 0 {
		return View{}
	}
	pick := previous.Holder
	if holders[self] != 0 {
		pick = self
	}
	if holders[pick] == 0 {
		for peer := range holders {
			if holders[pick] == 0 || preferred(role, peer, pick) {
				pick = peer
			}
		}
	}
	return View{Holder: pick, Run: holders[pick], Reachable: true, Contested: len(holders) > 1}
}

// A finite rank slot lets the next worker proceed if the best offer cannot
// start. Withdrawals can bring this deadline forward. New offers cannot
// postpone it after the initial discovery interval.
type vacancy struct {
	due   time.Time
	start time.Time
}

func (v *vacancy) ready(now time.Time, delay, spacing time.Duration, ahead int) bool {
	if v.start.IsZero() {
		v.start = now.Add(delay)
	}
	if now.Before(v.start) {
		return false
	}
	due := v.start.Add(time.Duration(ahead) * spacing)
	if v.due.IsZero() || due.Before(v.due) {
		v.due = due
	}
	return !now.Before(v.due)
}
