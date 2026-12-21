package localmesh

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/shared/asyncdiag"
)

// A socket can remain attached after Babel has expired its neighbour. Retire
// only an incarnation whose two-way liveness was previously confirmed; setup,
// route-proof gaps and explicit Infinity IHUs do not spend a new grace timer.
// The actor signals the existing per-link lifetime owner instead of closing a
// potentially blocking Bluetooth/TLS stream or starting another goroutine.
func (n *Node) retireExpiredBabelPeers(snapshot babel.Snapshot) {
	for _, neighbour := range snapshot.Neighbours {
		p := n.peers[neighbour.Link]
		if p == nil {
			continue
		}
		if neighbour.Reachable {
			p.babelConfirmed = true
		}
		if !p.babelConfirmed || !neighbour.LivenessExpired || p.babelRetiring || p.retire == nil {
			continue
		}
		p.babelRetiring = true
		p.signalRetire()
		asyncdiag.Print(fmt.Sprintf("wendy net local carrier retirement peer=%q link=%d transport=%q reason=%q",
			p.device.Principal(), p.id, diagnosticText(p.transport, 32), "babel-liveness-expired"))
	}
}

// notAfter belongs to the certificate clock. deadline carries a monotonic
// reading so a backward clock correction cannot buy the link more time.
type linkCertificateLifetime struct {
	notAfter time.Time
	deadline time.Time
	// chain is the carrier's authenticated presentation, rechecked for
	// revocation while the link lives.
	chain [][]byte
}

func (n *Node) certificateClocks() (now, certificateNow time.Time) {
	now = time.Now()
	policy := n.Credentials.CertificateTimePolicy()
	return now, policy.BaseTime(policy.WallTime())
}

func (l *linkCertificateLifetime) expired(now, certificateNow time.Time) bool {
	if l.notAfter.IsZero() {
		return false
	}
	l.deadline = minTime(l.deadline, now.Add(l.notAfter.Sub(certificateNow)))
	return !now.Before(l.deadline)
}

// Handshake verification admits a link; it does not keep it. Like operator
// links, a device link ends with the earlier certificate that admitted it. The
// maintenance tick compares that end with the local certificate clock, never a
// peer-supplied time, and signals the same per-link lifetime owner.
func (n *Node) retireExpiredCertificatePeers() {
	now, certificateNow := n.certificateClocks()
	for _, p := range n.peers {
		if p.retiring() || !p.certificateLifetime.expired(now, certificateNow) {
			continue
		}
		p.signalRetire()
		asyncdiag.Print(fmt.Sprintf("wendy net local carrier retirement peer=%q link=%d transport=%q reason=%q",
			p.device.Principal(), p.id, diagnosticText(p.transport, 32), "certificate-expired"))
	}
}

func (p *nodePeer) signalRetire() {
	p.retireOnce.Do(func() { close(p.retire) })
}

func (p *nodePeer) signalCapacityRetire() {
	p.retireOnce.Do(func() {
		p.capacityRetire.Store(true)
		if p.capacityLease != nil {
			p.capacityLease.capacityClosing.Store(true)
		}
		close(p.retire)
	})
}

func (p *nodePeer) retiring() bool {
	if p.babelRetiring {
		return true
	}
	select {
	case <-p.retire:
		return true
	default:
		return false
	}
}

// Exactly one lifetime owner belongs to each admitted attachment. It also
// handles node/attachment cancellation, and Attach joins it during cleanup.
func (n *Node) closePeerOnDone(ctx context.Context, cancel context.CancelFunc, p *nodePeer) {
	select {
	case <-n.ctx.Done():
		cancel()
	case <-ctx.Done():
	case <-p.retire:
		cancel()
	}
	_ = p.link.Close()
}
