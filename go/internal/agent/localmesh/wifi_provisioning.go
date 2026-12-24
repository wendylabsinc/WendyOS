package localmesh

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const (
	CapabilityWiFiProvisioningReview = "wifi-provisioning-review"
	maxWiFiProvisioningReviews       = 256
	eligibleForReview                = "eligible_for_direct_provisioning_review"
)

// The existing signed manifest is the only publication. Never put request,
// recipient or policy data in discovery, even on an authenticated carrier.
func (c *TCPConfig) advertiseWiFiProvisioningReview(m *Manifest) {
	if c.HasCarrier() && c.WiFiProvisioningReview && m.Owner == nil && !m.Withdraw &&
		m.AgentTransport == AgentMTLS && m.AgentPort != 0 && !slices.Contains(m.Caps, CapabilityWiFiProvisioningReview) {
		m.Caps = append(m.Caps, CapabilityWiFiProvisioningReview)
	}
}

// WiFiProvisioningRequest is local evidence, never a wire message.
// VerifySessionPeer must recheck the existing end-to-end session's peer
// through VerifyTLS. Leave it nil without such a channel. Discovery and
// neighbour identity alone cannot supply this evidence.
type WiFiProvisioningRequest struct {
	ID                  uuid.UUID
	IssuedAt, ExpiresAt time.Time
	RecipientRequested  bool
	VerifySessionPeer   func(time.Time) (Identity, error)
}

// WiFiProvisioningConsent records explicit local approval for one recipient
// and request. AuthorityCurrentUntil is the earliest expiry of owner policy,
// operator authorization and positive revocation evidence. Unknown or revoked
// evidence leaves it zero. Only synthetic callers supply this pending security review.
type WiFiProvisioningConsent struct {
	RequestID             uuid.UUID
	Recipient             meshid.Device
	OwnerProfileShareable bool
	OperatorAuthorized    bool
	RecipientAuthorized   bool // The operator explicitly approved this recipient.
	ClockTrusted          bool
	AuthorityCurrentUntil time.Time
	Platform              string
	PlatformSupported     bool
}

// WiFiProvisioningDecision is a point-in-time review result, never a grant.
// Only the time and fixed status belong in audit output.
type WiFiProvisioningDecision struct {
	At        time.Time `json:"at"`
	Status    string    `json:"status"`
	recipient meshid.Device
}

func (d WiFiProvisioningDecision) EligibleFor(peer meshid.Device) bool {
	return d.Status == eligibleForReview && peer.IsValid() && d.recipient == peer
}

// WiFiProvisioningPolicy consumes each request once within a single local
// review session. A future live integration must establish freshness across
// sessions and restarts before accepting any external requests.
type WiFiProvisioningPolicy struct {
	mu   sync.Mutex
	last time.Time
	seen map[uuid.UUID]time.Time
}

// Decide checks current donor settings, independent consent and the verified
// nearby recipient. No profile, network identifier or payload crosses this boundary.
func (p *WiFiProvisioningPolicy) Decide(
	ctx context.Context, cfg *TCPConfig, view NodeSnapshot,
	req WiFiProvisioningRequest, consent WiFiProvisioningConsent, now time.Time,
) WiFiProvisioningDecision {
	result := WiFiProvisioningDecision{At: now.UTC(), Status: "not_eligible"}
	if !cfg.HasCarrier() || !cfg.WiFiProvisioningReview {
		result.Status = "disabled"
		return result
	}
	if !consent.ClockTrusted || now.IsZero() || req.ID == uuid.Nil || req.ID != consent.RequestID ||
		req.IssuedAt.IsZero() || req.IssuedAt.After(now) || req.ExpiresAt.Sub(req.IssuedAt) > MaxLease {
		return result
	}
	if !now.Before(req.ExpiresAt) {
		result.Status = "expired"
		return result
	}
	// Extending a request's dates cannot reuse an unexpired approval.
	until := req.ExpiresAt
	if consent.AuthorityCurrentUntil.After(until) {
		until = consent.AuthorityCurrentUntil
	}
	if rejection := p.consume(req.ID, until.UTC(), result.At); rejection != "" {
		result.Status = rejection
		return result
	}
	if ctx.Err() != nil {
		result.Status = "cancelled"
		return result
	}
	if !req.RecipientRequested || req.VerifySessionPeer == nil || !consent.OwnerProfileShareable ||
		!consent.OperatorAuthorized || !consent.RecipientAuthorized || !consent.AuthorityCurrentUntil.After(now) ||
		!consent.PlatformSupported || (consent.Platform != PlatformWendyOS && consent.Platform != PlatformLite) {
		return result
	}

	peer, err := req.VerifySessionPeer(now)
	if ctx.Err() != nil {
		result.Status = "cancelled"
		return result
	}
	if err != nil || peer.NotBefore.IsZero() || now.Before(peer.NotBefore) || !now.Before(peer.NotAfter) ||
		!view.Self.IsValid() || view.Self.IsOperator() || !peer.Device.IsValid() || peer.Device.IsOperator() ||
		peer.Device != consent.Recipient || peer.Device == view.Self || peer.Device.Tenant() != view.Self.Tenant() ||
		view.CapturedAt.Before(req.IssuedAt) || view.CapturedAt.After(now) || !view.HasOtherForwardingLink(peer.Device, 0) {
		return result
	}
	result.Status = eligibleForReview
	result.recipient = peer.Device
	return result
}

// Reserve before calling the verifier so concurrent attempts, cancellations
// and denials all consume the same request. Never evict a live entry to make room.
func (p *WiFiProvisioningPolicy) consume(id uuid.UUID, expiry, now time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if now.Before(p.last) {
		return "not_eligible"
	}
	p.last = now
	for seen, deadline := range p.seen {
		if !deadline.After(now) {
			delete(p.seen, seen)
		}
	}
	if _, seen := p.seen[id]; seen {
		return "replayed"
	}
	if len(p.seen) >= maxWiFiProvisioningReviews {
		return "not_eligible"
	}
	if p.seen == nil {
		p.seen = make(map[uuid.UUID]time.Time)
	}
	p.seen[id] = expiry
	return ""
}
