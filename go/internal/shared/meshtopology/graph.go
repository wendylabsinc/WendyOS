// Package meshtopology encodes directed, authenticated observations for one
// ordered mesh topology subscription. No observation grants routing authority.
package meshtopology

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// Graph is keyed by the complete device or operator installation. Details may
// contain a wider directory. Only identities used by a report are exported.
type Graph struct {
	Tenant  meshid.Tenant
	Reports map[meshid.Device]Report
	Details map[meshid.Device]Detail
	Partial bool
}

type Report struct {
	Status   Status
	Links    []Link
	StaleAge uint32 // Seconds already stale when the baseline was captured.
}

type Status uint32

const (
	Current Status = iota
	Stale
	Unavailable
	Unsupported
	Truncated
)

func (s Status) String() string {
	if s > Truncated {
		return "unknown"
	}
	return [...]string{"current", "stale", "unavailable", "unsupported", "truncated"}[s]
}

type Link struct {
	// ID is a local incarnation, unique at this reporter. Never a wire ID.
	ID        uint64
	Peer      meshid.Device
	Transport string
	Cost      uint16
}

type Detail struct {
	Name, Platform              string
	AgentVersion                string
	OS, OSVersion               string
	DeviceType, CPUArchitecture string
	Caps                        []string
	Unavailable                 bool
}

// Direct projects only this node's links, retaining parallel carriers.
func Direct(s localmesh.NodeSnapshot) Graph {
	var r Report
	for _, l := range s.Links {
		if l.Retiring || !l.Device.IsValid() || l.Device.Tenant() != s.Self.Tenant() || l.ID == 0 {
			continue
		}
		r.Links = append(r.Links, Link{ID: uint64(l.ID), Peer: l.Device, Transport: cmp.Or(l.InterfaceCarrier, l.Transport), Cost: l.Cost})
	}
	return Graph{Tenant: s.Self.Tenant(), Reports: map[meshid.Device]Report{s.Self: r}}
}

// Details projects public, live metadata from an admitted directory. Never
// include certificate material, private endpoints or expired announcements.
func Details(s localmesh.NodeSnapshot, now time.Time) map[meshid.Device]Detail {
	out := make(map[meshid.Device]Detail, len(s.Devices))
	for _, m := range s.Devices {
		if m.Withdraw || m.LeaseRemaining(now) <= 0 {
			continue
		}
		peer, err := m.Peer(s.Self.Tenant())
		if err != nil {
			continue
		}
		d := Detail{Name: m.Name, Platform: m.Platform, Caps: slices.Clone(m.Caps)}
		if a := m.Agent; a != nil {
			d.AgentVersion = a.Version
			d.OS = a.OS
			d.OSVersion = a.OSVersion
			d.DeviceType = a.DeviceType
			d.CPUArchitecture = a.CPUArchitecture
		}
		out[peer] = d
	}
	return out
}

const (
	// Limit one authenticated reporter independently of the aggregate.
	maxDirectLinks = 1024
	maxLinks       = 1 << 16
	maxEndpoints   = 1 << 14
	maxTexts       = 1 << 16
	maxBytes       = 4 << 20
)

var (
	ErrInvalid = errors.New("invalid mesh topology")
	ErrLimit   = errors.New("mesh topology limit exceeded")
)

var carriers = [...]string{"unknown", "infrastructure-wifi", "ble", "nan", "espnow", "ethernet", "tcp", "quic", "tls-stream", "lite-usb"}
var costs = [...]uint16{64, 128, 256, 512, 1024, 2048, 4096}

func costCode(cost uint16) uint32 {
	if i := slices.Index(costs[:], cost); i >= 0 {
		return uint32(i)
	}
	return 7 + uint32(cost)
}

func descriptor(l Link) uint32 {
	return costCode(l.Cost)*16 + uint32(max(0, slices.Index(carriers[:], l.Transport)))
}

func decodeLink(id uint64, peer meshid.Device, code uint32) (Link, error) {
	carrier, cost := code%16, code/16
	if carrier >= uint32(len(carriers)) || cost == 7 || cost >= 7+65535 {
		return Link{}, ErrInvalid
	}
	if cost < 7 {
		cost = uint32(costs[cost])
	} else {
		cost -= 7
	}
	return Link{ID: id, Peer: peer, Cost: uint16(cost), Transport: carriers[carrier]}, nil
}
