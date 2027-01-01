// Package carriers discovers and maintains the bounded physical links of one
// broker-owned mesh node. Advertisements are scheduling hints; Connect owns TLS
// authentication, peer admission and the complete attached link lifetime.
package carriers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// ErrUnsupportedPeer is a normal negotiated capability mismatch, not an authentication fallback.
var ErrUnsupportedPeer = errors.New("the router does not support the required Wendy Net connection protocol")

const (
	TCP  = "tcp"
	QUIC = "quic"
	BLE  = "ble"
)

// Candidate is an unauthenticated discovery hint. Device may be zero when BLE
// supplies only a short UUID hint. It must never be synthesized from that hint.
type Candidate struct {
	Device        meshid.Device
	Address       string
	Transport     string
	Cost          uint16
	PSM           uint16
	Hint          [4]byte
	NetworkHash   [2]byte
	Capabilities  byte
	InterfaceName string
	authenticated func(meshid.Device)
	attached      func(babel.LinkID)
}

// Authenticated records the exact peer ONLY after the caller has verified the
// primary TLS identity and any advertised identity/installation binding. Call
// before rejecting a redundant path so a known BLE radio need not repeatedly
// authenticate while a cheaper LAN path remains healthy.
func (c Candidate) Authenticated(peer meshid.Device) {
	if c.authenticated != nil {
		c.authenticated(peer)
	}
}

// AttachedLink records only the actual local Node incarnation after admission.
// Authentication and the Node's installed route snapshot remain independent.
func (c Candidate) AttachedLink(id babel.LinkID) {
	if c.attached != nil {
		c.attached(id)
	}
}

func (c Candidate) key() string { return fmt.Sprintf("%s/%s/%d", c.Transport, c.Address, c.PSM) }
func (c Candidate) valid() bool {
	if c.Address == "" || len(c.Address) > 512 || c.Cost == 0 {
		return false
	}
	switch c.Transport {
	case TCP, QUIC:
		_, port, err := net.SplitHostPort(c.Address)
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(port)
		return err == nil && n > 0 && n <= 65535
	case BLE:
		return c.PSM >= 0x80 && c.PSM <= 0xff
	}
	return false
}
func (c Candidate) sameAdvertisement(d Candidate) bool {
	return c.Device == d.Device && c.Address == d.Address && c.Transport == d.Transport && c.PSM == d.PSM && c.Hint == d.Hint && c.NetworkHash == d.NetworkHash && c.Capabilities == d.Capabilities
}

// Source emits complete fresh snapshots, not an accumulating roster. A source
// must honor cancellation and bound the number of retained observations.
type Source func(context.Context, func([]Candidate)) error

type sourceReadyKey struct{}
type sourceReport func(name string, available func() bool, err error)
type sourceStartingKey struct{}

// NamedSource identifies a check before the first result, even when adapter
// setup blocks. A source that exits before reporting readiness is unavailable.
func NamedSource(name string, source Source) Source {
	return func(ctx context.Context, emit func([]Candidate)) error {
		if start, ok := ctx.Value(sourceStartingKey{}).(func(string)); ok {
			start(name)
		}
		err := source(ctx, emit)
		// Publish the cause with the withdrawal, before the initial scan
		// can complete and a foreground caller reads the result.
		if report, ok := ctx.Value(sourceReadyKey{}).(sourceReport); ok {
			report(name, nil, err)
		}
		return err
	}
}

// ReportSourceReady records local setup by the source that owns this name.
// A scan can start successfully before any device is advertising.
func ReportSourceReady(ctx context.Context, name string, up bool) {
	var available func() bool
	if up {
		available = func() bool { return true }
	}
	reportSourceAvailability(ctx, name, available)
}

// Polled sources can check that an observed interface still exists between scans.
func reportSourceAvailability(ctx context.Context, name string, available func() bool) {
	if report, ok := ctx.Value(sourceReadyKey{}).(sourceReport); ok {
		report(name, available, nil)
	}
}

type Limits struct {
	Candidates       int
	Connections      int
	Attempts         int
	BLEConnections   int
	RetryDelay       time.Duration
	CandidateTTL     time.Duration
	AuthenticatedTTL time.Duration
	PollInterval     time.Duration
}

// Config supplies the already-running node's authenticated view and attachment
// callback. A nil Sources slice selects native discovery; a non-nil empty slice
// intentionally runs no discovery. By default TCP and BLE are usable; callers
// explicitly add QUIC once their operator carrier implements it.
type Config struct {
	Credentials *localmesh.Credentials
	Snapshot    func() localmesh.NodeSnapshot
	Connect     func(context.Context, Candidate) error
	// Seeds are persistent first-hop candidates, bounded by Limits.Candidates.
	// Fresh discovery may update their metadata without removing reconnect intent.
	Seeds               []Candidate
	Sources             []Source
	SupportedTransports []string
	Limits              Limits
	Status              func(error)
	// SourceStarting identifies the local check before it reports readiness.
	SourceStarting func(name string)
	// SourceReady registers a current availability check. A nil check withdraws the source.
	SourceReady func(name string, available func() bool, err error)
	// InitialScanComplete runs once after every source has reported local readiness,
	// emitted its first candidate snapshot, or returned. Candidate-only sources
	// still need an authenticated link to establish which carrier is usable.
	InitialScanComplete func(hasPendingCandidates bool)
	// now permits deterministic local scheduling tests; production uses time.Now.
	now func() time.Time
}

func (c *Config) defaults() error {
	if c.Credentials == nil || !c.Credentials.Device.Tenant().IsValid() || c.Connect == nil {
		return errors.New("carrier discovery requires authenticated mesh credentials and an attachment callback")
	}
	l := &c.Limits
	if l.Candidates == 0 {
		l.Candidates = 256
	}
	if l.Connections == 0 {
		l.Connections = 8
	}
	if l.Attempts == 0 {
		l.Attempts = 2
	}
	if l.BLEConnections == 0 {
		l.BLEConnections = 2
	}
	if l.Candidates < 1 || l.Candidates > 1024 || l.Connections < 1 || l.Connections > 64 || l.Attempts < 1 || l.Attempts > l.Connections || l.BLEConnections < 0 || l.BLEConnections > l.Connections {
		return errors.New("invalid bounded carrier limits")
	}
	if l.RetryDelay == 0 {
		l.RetryDelay = 5 * time.Second
	}
	if l.CandidateTTL == 0 {
		l.CandidateTTL = 30 * time.Second
	}
	if l.AuthenticatedTTL == 0 {
		l.AuthenticatedTTL = time.Minute
	}
	if l.PollInterval == 0 {
		l.PollInterval = 250 * time.Millisecond
	}
	if l.RetryDelay < time.Millisecond || l.CandidateTTL <= 0 || l.AuthenticatedTTL <= 0 || l.PollInterval < time.Millisecond {
		return errors.New("invalid carrier timing")
	}
	if len(c.Seeds) > l.Candidates {
		return errors.New("seed candidates exceed carrier candidate limit")
	}
	for _, seed := range c.Seeds {
		if !seed.valid() || (seed.Device != (meshid.Device{}) && seed.Device.Tenant() != c.Credentials.Device.Tenant()) {
			return errors.New("invalid seed candidate")
		}
	}
	if len(c.SupportedTransports) == 0 {
		c.SupportedTransports = []string{TCP, BLE}
	}
	for _, s := range c.SupportedTransports {
		if s != TCP && s != QUIC && s != BLE {
			return errors.New("unsupported carrier transport")
		}
	}
	return nil
}
