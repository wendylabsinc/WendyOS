package localmesh

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

const (
	CapabilityWiFiProvisioningReview = "wifi-provisioning-review"
	maxWiFiProvisioningReviews       = 256
	pendingConsent                   = "awaiting_consent"
	eligibleForReview                = "eligible_for_direct_provisioning_review"
)

func (m Manifest) supportsWiFiReview() bool {
	return m.Owner == nil && !m.Withdraw && m.AgentTransport == AgentMTLS && m.AgentPort != 0 &&
		(m.Platform == PlatformWendyOS || m.Platform == PlatformLite)
}

// Only the fixed hint belongs in discovery. Preserve unrelated capabilities.
func (c *TCPConfig) advertiseWiFiProvisioningReview(m *Manifest) {
	enabled := c.HasCarrier() && c.WiFiProvisioningReview && m.supportsWiFiReview()
	i := slices.Index(m.Caps, CapabilityWiFiProvisioningReview)
	if !enabled && i >= 0 {
		m.Caps = slices.Delete(slices.Clone(m.Caps), i, i+1)
		if len(m.Caps) == 0 {
			m.Caps = nil
		}
	} else if enabled && i < 0 {
		caps := append(slices.Clone(m.Caps), CapabilityWiFiProvisioningReview)
		if validateManifestNames(caps) == nil {
			m.Caps = caps
		}
	}
}

// Never promote a raw announcement or a relayed route to a direct peer.
// AdmittedUntil is set locally by the directory after signature verification.
func (s NodeSnapshot) wifiReviewPeer(peer meshid.Device, now time.Time) (Manifest, bool) {
	if !s.Self.IsValid() || s.Self.IsOperator() || !peer.IsValid() || peer.IsOperator() ||
		peer == s.Self || peer.Tenant() != s.Self.Tenant() || s.CapturedAt.IsZero() ||
		s.CapturedAt.After(now) || !s.HasOtherForwardingLink(peer, 0) {
		return Manifest{}, false
	}
	for _, m := range s.Devices {
		if m.Owner == nil && m.Device == peer.UUID() {
			return m, m.supportsWiFiReview() && m.AdmittedUntil.After(now)
		}
	}
	return Manifest{}, false
}

// WiFiProvisioningAvailable is a recipient-side hint only. A donor checks
// independent local authority even when discovery still shows an old hint.
func (s NodeSnapshot) WiFiProvisioningAvailable(donor meshid.Device, now time.Time) bool {
	m, ok := s.wifiReviewPeer(donor, now)
	return ok && slices.Contains(m.Caps, CapabilityWiFiProvisioningReview)
}

// WiFiProvisioningSession is a trusted local source, never a peer message.
// Snapshot returns a current immutable view. SessionID must change on
// reconnect or re-enrollment. VerifySessionPeer must honor cancellation
// and verify the current protected session's peer through VerifyTLS.
// Only the synthetic tests supply this interface.
type WiFiProvisioningSession interface {
	Snapshot() WiFiProvisioningEvidence
	VerifySessionPeer(context.Context, time.Time) (Identity, error)
}

// AuthorityCurrentUntil is the earliest expiry of owner policy, operator
// authorization and positive revocation evidence. Unknown evidence leaves
// it zero. AuthorizedRecipient comes from that policy, never from discovery.
type WiFiProvisioningEvidence struct {
	SessionID             uuid.UUID
	Now                   time.Time
	ClockTrusted          bool
	Config                *TCPConfig
	View                  NodeSnapshot
	OwnerProfileShareable bool
	OperatorAuthorized    bool
	AuthorizedRecipient   meshid.Device
	AuthorityCurrentUntil time.Time
	PlatformSupported     bool
}

// WiFiProvisioningRequest describes one explicit request observed locally on
// a protected session. These identifiers are never published or sent.
type WiFiProvisioningRequest struct {
	ID, SessionID       uuid.UUID
	IssuedAt, ExpiresAt time.Time
	RecipientRequested  bool
}

// WiFiProvisioningPrompt binds a local user decision to one pending review.
type WiFiProvisioningPrompt struct {
	Recipient meshid.Device `json:"-" cbor:"-"`
	id        uuid.UUID
}

// WiFiProvisioningDecision is audit metadata only. It grants no access.
type WiFiProvisioningDecision struct {
	At     time.Time `json:"at"`
	Status string    `json:"status"`
}

// WiFiProvisioningPolicy is shared across local reviews. All state is
// ephemeral. Prior prompts are invalid after a new session or a restart.
type WiFiProvisioningPolicy struct {
	mu   sync.Mutex
	last time.Time
	seen map[uuid.UUID]time.Time
}

// WiFiProvisioningReview binds one local prompt to one request and session.
// The owner must revoke it on withdrawal, even if policy is later restored.
type WiFiProvisioningReview struct {
	mu       sync.Mutex
	ctx      context.Context
	stop     context.CancelCauseFunc
	session  WiFiProvisioningSession
	request  WiFiProvisioningRequest
	donor    meshid.Device
	prompt   WiFiProvisioningPrompt
	until    time.Time
	decision WiFiProvisioningDecision
}

var errReviewRevoked = errors.New("provisioning consent revoked")

// Begin consumes the request before checking its peer. ctx must end with
// the authenticated session. Cancel an abandoned prompt or Revoke consent.
func (p *WiFiProvisioningPolicy) Begin(ctx context.Context, session WiFiProvisioningSession, req WiFiProvisioningRequest) *WiFiProvisioningReview {
	lifetime, stop := context.WithCancelCause(ctx)
	r := &WiFiProvisioningReview{ctx: lifetime, stop: stop, session: session, request: req, until: req.ExpiresAt}
	if session == nil {
		r.finish("not_eligible")
		return r
	}
	e := session.Snapshot()
	r.donor = e.View.Self
	r.prompt = WiFiProvisioningPrompt{Recipient: e.AuthorizedRecipient, id: uuid.New()}
	// A well-formed request consumes its ID even when the operator declines
	// or current authority is missing. Do not let an invalid clock prune IDs.
	if e.ClockTrusted && !e.Now.IsZero() && req.ID != uuid.Nil && req.SessionID != uuid.Nil &&
		req.SessionID == e.SessionID && !req.IssuedAt.After(e.Now) && req.IssuedAt.Add(MaxLease).After(e.Now) {
		if status := p.consume(req.ID, req.IssuedAt.Add(MaxLease).UTC(), e.Now.UTC()); status != "" {
			r.decision.At = e.Now.UTC()
			r.finish(status)
			return r
		}
	}
	if !r.check(e) {
		return r
	}
	r.decision.Status = pendingConsent
	r.refresh()
	return r
}

// Prompt returns only a current pending prompt. Callers must present the
// exact recipient to the operator and pass that prompt back to Decide.
func (r *WiFiProvisioningReview) Prompt() (WiFiProvisioningPrompt, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refresh().Status != pendingConsent {
		return WiFiProvisioningPrompt{}, false
	}
	return r.prompt, true
}

// Decide records explicit local consent once. Only EligibleFor checks
// whether a past approval still applies to the intended recipient.
func (r *WiFiProvisioningReview) Decide(prompt WiFiProvisioningPrompt, approved bool) WiFiProvisioningDecision {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.decision.Status == eligibleForReview {
		if r.refresh().Status != eligibleForReview {
			return r.decision
		}
		return WiFiProvisioningDecision{At: r.decision.At, Status: "replayed"}
	}
	if r.decision.Status != pendingConsent {
		return r.decision
	}
	if !r.check(r.session.Snapshot()) {
		return r.decision
	}
	if prompt != r.prompt {
		return r.finish("not_eligible")
	}
	if !approved {
		return r.finish("declined")
	}
	if r.refresh().Status == pendingConsent {
		r.decision.Status = eligibleForReview
	}
	return r.decision
}

func (r *WiFiProvisioningReview) Cancel() { r.stop(context.Canceled) }
func (r *WiFiProvisioningReview) Revoke() { r.stop(errReviewRevoked) }

func (r *WiFiProvisioningReview) Status() WiFiProvisioningDecision {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refresh()
}

// EligibleFor rechecks the live evidence. An old audit result cannot be used
// to keep authorization alive after withdrawal or a session change.
func (r *WiFiProvisioningReview) EligibleFor(peer meshid.Device) bool {
	return peer == r.prompt.Recipient && r.Status().Status == eligibleForReview
}

func (r *WiFiProvisioningReview) finish(status string) WiFiProvisioningDecision {
	r.decision.Status = status
	r.session = nil
	r.stop(nil)
	return r.decision
}

// Check both sides of the verifier call. Withdrawals and clock corrections
// may shorten a review's lifetime but cannot renew it.
func (r *WiFiProvisioningReview) refresh() WiFiProvisioningDecision {
	if r.decision.Status != pendingConsent && r.decision.Status != eligibleForReview {
		return r.decision
	}
	if !r.check(r.session.Snapshot()) {
		return r.decision
	}
	// Bound a slow verifier by the shortest remaining local validity window.
	ctx, cancel := context.WithTimeout(r.ctx, r.until.Sub(r.decision.At))
	defer cancel()
	peer, err := r.session.VerifySessionPeer(ctx, r.decision.At)
	if !r.check(r.session.Snapshot()) {
		return r.decision
	}
	if ctx.Err() == context.DeadlineExceeded {
		return r.finish("expired")
	}
	if err != nil || peer.Device != r.prompt.Recipient || peer.NotBefore.IsZero() ||
		r.decision.At.Before(peer.NotBefore) || !peer.NotAfter.After(r.decision.At) {
		return r.finish("not_eligible")
	}
	r.limit(peer.NotAfter)
	return r.decision
}

func (r *WiFiProvisioningReview) limit(until time.Time) {
	if until.Before(r.until) {
		r.until = until
	}
}

func (r *WiFiProvisioningReview) check(e WiFiProvisioningEvidence) bool {
	req, now := r.request, e.Now.UTC()
	prior := r.decision.At
	r.decision.At = now
	switch {
	case context.Cause(r.ctx) == errReviewRevoked:
		r.finish("revoked")
	case r.ctx.Err() != nil:
		r.finish("cancelled")
	case !e.Config.HasCarrier() || !e.Config.WiFiProvisioningReview:
		r.finish("disabled")
	case !e.ClockTrusted || now.IsZero() || now.Before(prior) || req.ID == uuid.Nil ||
		req.SessionID == uuid.Nil || req.SessionID != e.SessionID || !req.RecipientRequested ||
		req.IssuedAt.IsZero() || req.IssuedAt.After(now) || req.ExpiresAt.Sub(req.IssuedAt) > MaxLease:
		r.finish("not_eligible")
	case !now.Before(r.until):
		r.finish("expired")
	case !e.OwnerProfileShareable || !e.OperatorAuthorized || !e.PlatformSupported ||
		e.View.Self != r.donor || e.AuthorizedRecipient != r.prompt.Recipient ||
		!e.AuthorityCurrentUntil.After(now) || e.View.CapturedAt.Before(req.IssuedAt):
		r.finish("not_eligible")
	default:
		m, ok := e.View.wifiReviewPeer(e.AuthorizedRecipient, now)
		if !ok {
			r.finish("not_eligible")
			return false
		}
		r.limit(m.AdmittedUntil)
		r.limit(e.AuthorityCurrentUntil)
		return true
	}
	return false
}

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
