package localmesh

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/shared/asyncdiag"
)

// A leased NAN data path takes time to negotiate again. Allow two regular
// Hello intervals to recover liveness on the existing path after its routes
// expire, while the routing actor continues to withdraw the unusable routes.
const nanBabelRecoveryWindow = 2 * babel.DefaultHelloInterval

// A socket can remain attached after Babel has expired its neighbour. Retire
// only an incarnation whose two-way liveness was previously confirmed; setup,
// route-proof gaps and explicit Infinity IHUs do not spend a new grace timer.
// The actor signals the existing per-link lifetime owner instead of closing a
// potentially blocking Bluetooth/TLS stream or starting another goroutine.
func (n *Node) retireExpiredBabelPeers(now time.Time, snapshot babel.Snapshot) {
	for _, neighbour := range snapshot.Neighbours {
		p := n.peers[neighbour.Link]
		if p == nil {
			continue
		}
		if neighbour.Reachable {
			p.babelConfirmed = true
		}
		if !neighbour.LivenessExpired {
			p.babelRetireAt = time.Time{}
			continue
		}
		if !p.babelConfirmed || p.babelRetiring || p.retire == nil {
			continue
		}
		if p.transport == "nan" {
			if p.babelRetireAt.IsZero() {
				p.babelRetireAt = now.Add(nanBabelRecoveryWindow)
			}
			if now.Before(p.babelRetireAt) {
				continue
			}
		}
		p.babelRetiring = true
		p.signalRetire()
		asyncdiag.Print(fmt.Sprintf("wendy net local carrier retirement peer=%q link=%d transport=%q reason=%q",
			p.device.Principal(), p.id, diagnosticText(p.transport, 32), "babel-liveness-expired"))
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
