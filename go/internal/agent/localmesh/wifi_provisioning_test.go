package localmesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

func TestWiFiProvisioningDiscovery(t *testing.T) {
	donor, recipient := testCredentials(t)
	off, err := DecodeTCPConfig([]byte(`{"ble":true}`))
	if err != nil {
		t.Fatal(err)
	}
	on, err := DecodeTCPConfig([]byte(`{"ble":true,"wifiProvisioningReview":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if off.WiFiProvisioningReview || !on.WiFiProvisioningReview || (&TCPConfig{WiFiProvisioningReview: true}).HasCarrier() {
		t.Fatal("provisioning must be opt-in and independent of carrier activation")
	}
	// Existing test nodes run pinned TLS, signed manifest gossip and Babel
	// over an in-memory pipe with a fake packet backend.
	a := runStaleClockNode(t, t.TempDir(), donor, func(n *Node) {
		on.advertiseWiFiProvisioningReview(&n.advertisement)
	})
	b := runStaleClockNode(t, t.TempDir(), recipient, func(n *Node) {
		off.advertiseWiFiProvisioningReview(&n.advertisement)
	})
	connectStaleClockNodes(t, a.node, b.node)
	for _, m := range waitStaleClockSnapshot(t, b.node, 2).Devices {
		if m.Device == donor.Device.UUID() {
			if !slices.Equal(m.Caps, []string{"wifi-provisioning-review"}) {
				t.Fatal("missing or unexpected donor capabilities", m.Caps)
			}
		} else if m.Caps != nil {
			t.Fatal("default settings changed the recipient manifest")
		}
	}

	// The test transport supplies only the authenticated peer, using the
	// ephemeral identity generated above. No profile or request goes on the wire.
	waitStaleClockForwarding(t, a.node, recipient.Device)
	f := newProvisioningFixture(t)
	f.cfg = *on
	f.view = a.node.Snapshot()
	f.request.IssuedAt = f.view.CapturedAt
	f.now = time.Now().UTC()
	f.request.VerifySessionPeer = func(now time.Time) (Identity, error) {
		return donor.VerifyTLS(recipient.Certificate.Certificate, now)
	}
	if d := f.decide(t.Context(), new(WiFiProvisioningPolicy)); !d.EligibleFor(recipient.Device) || d.EligibleFor(donor.Device) {
		t.Fatal("wrong recipient binding for verified test peer", d.Status)
	}
}

func TestWiFiProvisioningManifestBytes(t *testing.T) {
	donor, _ := testDevices(t)
	off := &TCPConfig{BLE: true}
	on := &TCPConfig{BLE: true, WiFiProvisioningReview: true}
	m := routeManifest(donor, time.Now())
	m.AgentTransport = AgentMTLS
	m.Caps = []string{CapabilitySensors}
	baseline, err := netwire.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []*TCPConfig{nil, off, {WiFiProvisioningReview: true}, on, on} {
		cfg.advertiseWiFiProvisioningReview(&m)
		if cfg == on && !slices.Equal(m.Caps, []string{CapabilitySensors, CapabilityWiFiProvisioningReview}) {
			t.Fatal("unexpected enabled capabilities", m.Caps)
		}
		// Removing the single fixed hint must restore the exact original bytes.
		original := m
		if cfg == on {
			original.Caps = original.Caps[:1]
		}
		got, err := netwire.Marshal(original)
		if err != nil || !bytes.Equal(got, baseline) {
			t.Fatal("provisioning changed other discovery metadata", err)
		}
	}
}

type provisioningFixture struct {
	cfg     TCPConfig
	view    NodeSnapshot
	request WiFiProvisioningRequest
	consent WiFiProvisioningConsent
	now     time.Time
	peer    Identity
}

func newProvisioningFixture(t *testing.T) *provisioningFixture {
	t.Helper()
	donor, recipient := testDevices(t)
	now := time.Now().UTC()
	id := uuid.New()
	f := &provisioningFixture{
		cfg:  TCPConfig{BLE: true, WiFiProvisioningReview: true},
		view: NodeSnapshot{Self: donor, CapturedAt: now, Links: []PeerLink{{ID: 1, Device: recipient, ForwardingReady: true}}},
		request: WiFiProvisioningRequest{
			ID: id, IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute),
			RecipientRequested: true,
		},
		consent: WiFiProvisioningConsent{
			RequestID: id, Recipient: recipient, OwnerProfileShareable: true,
			OperatorAuthorized: true, RecipientAuthorized: true, ClockTrusted: true,
			AuthorityCurrentUntil: now.Add(time.Minute), Platform: PlatformWendyOS, PlatformSupported: true,
		},
		now:  now,
		peer: Identity{Device: recipient, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)},
	}
	f.request.VerifySessionPeer = func(time.Time) (Identity, error) { return f.peer, nil }
	return f
}

func (f provisioningFixture) decide(ctx context.Context, policy *WiFiProvisioningPolicy) WiFiProvisioningDecision {
	return policy.Decide(ctx, &f.cfg, f.view, f.request, f.consent, f.now)
}

// Mirrors the 17 synthetic cases in #3458 at 80a8b7be1d. A positive
// result ends at policy review. Neither platform attempts association.
func TestWiFiProvisioningReview(t *testing.T) {
	const eligible = "eligible_for_direct_provisioning_review"
	wrong := testDevice(t, testPrincipal(testTenantUUID, testDeviceCID))
	foreign := testDevice(t, testPrincipal(testOtherTenant, testDeviceBID))
	operator, err := meshid.PeerFromPrincipal("spiffe://wendy.sh/tenant/" + testTenantUUID + "/operator/test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*provisioningFixture)
		want   string
	}{
		{"default_disabled", func(f *provisioningFixture) { *f = provisioningFixture{} }, "disabled"},
		{"wendyos_direct_association_review", func(f *provisioningFixture) {}, eligible},
		{"supported_wendy_lite_direct_association_review", func(f *provisioningFixture) { f.consent.Platform = PlatformLite }, eligible},
		{"donor_disabled_or_withdrawn", func(f *provisioningFixture) { f.cfg.WiFiProvisioningReview = false }, "disabled"},
		{"profile_not_owner_approved_or_shareable", func(f *provisioningFixture) { f.consent.OwnerProfileShareable = false }, "not_eligible"},
		{"operator_not_authorized", func(f *provisioningFixture) { f.consent.OperatorAuthorized = false }, "not_eligible"},
		{"recipient_did_not_consent", func(f *provisioningFixture) { f.request.RecipientRequested = false }, "not_eligible"},
		{"unapproved_recipient_same_tenant", func(f *provisioningFixture) { f.consent.RecipientAuthorized = false }, "not_eligible"},
		{"discovery_spoof_or_unenrolled", func(f *provisioningFixture) { f.peer = Identity{} }, "not_eligible"},
		{"wrong_intended_recipient", func(f *provisioningFixture) { f.consent.Recipient = wrong }, "not_eligible"},
		{"cross_tenant", func(f *provisioningFixture) {
			f.peer.Device = foreign
			f.consent.Recipient = foreign
			f.view.Links[0].Device = foreign
		}, "not_eligible"},
		{"revoked_expired_or_offline_unknown", func(f *provisioningFixture) { f.consent.AuthorityCurrentUntil = time.Time{} }, "not_eligible"},
		{"untrusted_or_unknown_clock", func(f *provisioningFixture) { f.consent.ClockTrusted = false }, "not_eligible"},
		{"stale_or_replayed_request", func(f *provisioningFixture) { f.request.ExpiresAt = f.now }, "expired"},
		{"authenticated_protected_channel_unavailable", func(f *provisioningFixture) { f.request.VerifySessionPeer = nil }, "not_eligible"},
		{"unsupported_platform", func(f *provisioningFixture) { f.consent.PlatformSupported = false }, "not_eligible"},
		{"factory_wendy_lite_without_trusted_enrollment", func(f *provisioningFixture) {
			f.consent.Platform = PlatformLite
			f.consent.PlatformSupported = false
			f.peer = Identity{}
		}, "not_eligible"},
		{"expired_identity", func(f *provisioningFixture) { f.peer.NotAfter = f.now }, "not_eligible"},
		{"future_identity", func(f *provisioningFixture) { f.peer.NotBefore = f.now.Add(time.Second) }, "not_eligible"},
		{"stale_authority", func(f *provisioningFixture) { f.consent.AuthorityCurrentUntil = f.now }, "not_eligible"},
		{"future_request", func(f *provisioningFixture) { f.request.IssuedAt = f.now.Add(time.Second) }, "not_eligible"},
		{"mismatched_request", func(f *provisioningFixture) { f.consent.RequestID = uuid.New() }, "not_eligible"},
		{"unknown_platform", func(f *provisioningFixture) { f.consent.Platform = "inert-placeholder" }, "not_eligible"},
		{"discovery_only", func(f *provisioningFixture) { f.view.Links = nil }, "not_eligible"},
		{"verifier_error", func(f *provisioningFixture) {
			f.request.VerifySessionPeer = func(time.Time) (Identity, error) { return f.peer, errors.New("inert-placeholder") }
		}, "not_eligible"},
		{"operator_peer", func(f *provisioningFixture) {
			f.peer.Device = operator
			f.consent.Recipient = operator
			f.view.Links[0].Device = operator
		}, "not_eligible"},
		{"stale_link_snapshot", func(f *provisioningFixture) { f.view.CapturedAt = f.request.IssuedAt.Add(-time.Second) }, "not_eligible"},
		{"self_request", func(f *provisioningFixture) { f.view.Self = f.peer.Device }, "not_eligible"},
		{"request_too_long", func(f *provisioningFixture) { f.request.ExpiresAt = f.now.Add(MaxLease) }, "not_eligible"},
		{"missing_request_id", func(f *provisioningFixture) {
			f.request.ID = uuid.Nil
			f.consent.RequestID = uuid.Nil
		}, "not_eligible"},
		{"retiring_link", func(f *provisioningFixture) { f.view.Links[0].Retiring = true }, "not_eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			tc.change(f)
			d := f.decide(t.Context(), new(WiFiProvisioningPolicy))
			var recipient meshid.Device
			if tc.want == eligible {
				recipient = f.consent.Recipient
			}
			if d.Status != tc.want || d.recipient != recipient {
				t.Fatalf("got %q with recipient %v, want %q with recipient %v", d.Status, d.recipient, tc.want, recipient)
			}
			audit, err := json.Marshal(d)
			if err != nil || string(audit) != `{"at":"`+f.now.Format(time.RFC3339Nano)+`","status":"`+tc.want+`"}` {
				t.Fatalf("unexpected audit output %s: %v", audit, err)
			}
		})
	}
}

func TestWiFiProvisioningOneShot(t *testing.T) {
	f := newProvisioningFixture(t)
	var policy WiFiProvisioningPolicy
	ctx, cancel := context.WithCancel(t.Context())
	f.request.VerifySessionPeer = func(time.Time) (Identity, error) {
		cancel()
		return f.peer, nil
	}
	defer cancel()
	if d := f.decide(ctx, &policy); d.Status != "cancelled" || d.recipient.IsValid() {
		t.Fatal("cancelled review did not stop", d)
	}
	if d := f.decide(t.Context(), &policy); d.Status != "replayed" || d.recipient.IsValid() {
		t.Fatal("cancelled request revived", d)
	}
	f = newProvisioningFixture(t)
	var wg sync.WaitGroup
	results := make(chan WiFiProvisioningDecision, 8)
	for range cap(results) {
		wg.Go(func() { results <- f.decide(t.Context(), &policy) })
	}
	wg.Wait()
	close(results)
	var eligible int
	for d := range results {
		if d.EligibleFor(f.consent.Recipient) {
			eligible++
		} else if d.Status != "replayed" || d.recipient.IsValid() {
			t.Fatal("unexpected duplicate decision", d)
		}
	}
	if eligible != 1 {
		t.Fatal("expected exactly one eligible review", eligible)
	}
}

func TestWiFiProvisioningReviewWindow(t *testing.T) {
	var policy WiFiProvisioningPolicy
	f := newProvisioningFixture(t)
	f.consent.AuthorityCurrentUntil = f.now.Add(2 * time.Minute)
	if d := f.decide(t.Context(), &policy); !d.EligibleFor(f.peer.Device) {
		t.Fatal(d.Status)
	}
	f.now = f.request.ExpiresAt
	f.view.CapturedAt = f.now
	f.request.IssuedAt = f.now
	f.request.ExpiresAt = f.now.Add(time.Second)
	if d := f.decide(t.Context(), &policy); d.Status != "replayed" {
		t.Fatal("extended dates reused consent", d.Status)
	}

	for i := 1; i < maxWiFiProvisioningReviews; i++ {
		if result := policy.consume(uuid.New(), f.request.ExpiresAt, f.now); result != "" {
			t.Fatal(result)
		}
	}
	if policy.consume(uuid.New(), f.request.ExpiresAt, f.now) == "" {
		t.Fatal("evicted a live review at capacity")
	}
	later := f.now.Add(3 * time.Minute)
	if policy.consume(uuid.New(), later.Add(time.Minute), later) != "" || len(policy.seen) != 1 {
		t.Fatal("expired reviews retained")
	}
	if policy.consume(f.request.ID, f.request.ExpiresAt, f.now) == "" {
		t.Fatal("clock rollback revived a review")
	}
}
