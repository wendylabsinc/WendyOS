package localmesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/netwire"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// The only test enrollment is issuance by the existing in-memory test CA.
// A mock packet backend and net.Pipe carry the signed manifest over pinned
// TLS. Neither participant has a Wi-Fi profile or a network connection.
func TestWiFiProvisioningSyntheticEnrollment(t *testing.T) {
	for _, platform := range []string{PlatformWendyOS, PlatformLite} {
		t.Run(platform, func(t *testing.T) {
			f := newProvisioningFixture(t)
			f.peer = Identity{}
			if r := f.begin(t); r.Status().Status != "not_eligible" {
				t.Fatal("an unenrolled fixture reached consent")
			}
			donor, recipient := testCredentials(t)
			on, err := DecodeTCPConfig([]byte(`{"ble":true,"wifiProvisioningReview":true}`))
			if err != nil {
				t.Fatal(err)
			}
			off, err := DecodeTCPConfig([]byte(`{"ble":true}`))
			if err != nil {
				t.Fatal(err)
			}
			a := runStaleClockNode(t, t.TempDir(), donor, func(n *Node) {
				on.advertiseWiFiProvisioningReview(&n.advertisement)
			})
			b := runStaleClockNode(t, t.TempDir(), recipient, func(n *Node) {
				n.advertisement.Platform = platform
				off.advertiseWiFiProvisioningReview(&n.advertisement)
			})
			disconnect := connectStaleClockNodes(t, a.node, b.node)
			waitStaleClockForwarding(t, a.node, recipient.Device)
			waitStaleClockForwarding(t, b.node, donor.Device)
			recipientView := b.node.Snapshot()
			if !recipientView.WiFiProvisioningAvailable(donor.Device, time.Now()) ||
				a.node.Snapshot().WiFiProvisioningAvailable(recipient.Device, time.Now()) {
				t.Fatal("expected only the opted-in donor to be available")
			}
			f = newProvisioningFixture(t)
			f.Config = on
			f.AuthorizedRecipient = recipient.Device
			f.EasyConnectEnrollee.Platform = platform
			f.request.IssuedAt = a.node.Snapshot().CapturedAt
			f.snapshot = func() WiFiProvisioningEvidence {
				e := f.WiFiProvisioningEvidence
				e.View = a.node.Snapshot()
				e.Now = time.Now().UTC()
				return e
			}
			f.verify = func(_ context.Context, now time.Time) (Identity, error) {
				return donor.VerifyTLS(recipient.Certificate.Certificate, now)
			}
			var policy WiFiProvisioningPolicy
			r := policy.Begin(t.Context(), f, f.request)
			prompt, ok := r.Prompt()
			if !ok || prompt.Recipient != recipient.Device || prompt.Platform != platform || r.EligibleFor(recipient.Device) {
				t.Fatal("expected explicit consent for enrolled recipient", r.Status())
			}
			if d := r.Decide(prompt, true); d.Status != eligibleForReview || !r.EligibleFor(recipient.Device) || r.EligibleFor(donor.Device) {
				t.Fatal("unexpected recipient binding", d)
			}
			calls := 0
			f.handoff = func(ctx context.Context, p WiFiProvisioningPrompt) WiFiEasyConnectReceipt {
				calls++
				if p != prompt || ctx.Err() != nil || r.Status().Status != "handing_off" {
					t.Fatal("unexpected platform prompt or state")
				}
				return WiFiEasyConnectReceipt{Prompt: p, Outcome: EasyConnectAccepted}
			}
			if d := r.Handoff(prompt); d.Status != "handoff_succeeded" || calls != 1 || r.EligibleFor(recipient.Device) {
				t.Fatal("synthetic platform receipt", d)
			}
			// A new approval must not survive loss of the protected carrier.
			f.request.ID = uuid.New()
			next := policy.Begin(t.Context(), f, f.request)
			prompt, ok = next.Prompt()
			if !ok || next.Decide(prompt, true).Status != eligibleForReview {
				t.Fatal("second request", next.Status())
			}
			disconnect()
			if next.Handoff(prompt).Status != "not_eligible" || calls != 1 {
				t.Fatal("lost direct connection remained eligible")
			}
		})
	}
}

func TestWiFiProvisioningConfigReload(t *testing.T) {
	donor, _ := testDevices(t)
	path := filepath.Join(t.TempDir(), CarrierConfigName)
	m := Manifest{Device: donor.UUID(), AgentPort: 443, AgentTransport: AgentMTLS, Platform: PlatformWendyOS}
	for _, tc := range []struct {
		settings string
		wantHint bool
	}{
		{"", false}, // Fresh installation, no settings file.
		{`{"wifiProvisioningReview":true}`, false},
		{`{"ble":true,"wifiProvisioningReview":true}`, true},
		{`{"ble":true,"wifiProvisioningReview":false}`, false},
		{`{"ble":true,"wifiProvisioningReview":true}`, true},
		{`{"ble":true}`, false},
	} {
		if tc.settings != "" {
			if err := os.WriteFile(path, []byte(tc.settings), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := LoadTCPConfig(path, donor)
		if err != nil {
			t.Fatal(err)
		}
		cfg.advertiseWiFiProvisioningReview(&m)
		if slices.Contains(m.Caps, CapabilityWiFiProvisioningReview) != tc.wantHint || (!tc.wantHint && m.Caps != nil) {
			t.Fatal("unexpected discovery state", tc.settings, m.Caps)
		}
	}
}

func TestWiFiProvisioningManifestBytes(t *testing.T) {
	donor, _ := testDevices(t)
	off := &TCPConfig{BLE: true}
	on := &TCPConfig{BLE: true, WiFiProvisioningReview: true}
	if (&TCPConfig{WiFiProvisioningReview: true}).HasCarrier() {
		t.Fatal("opt-in started a carrier")
	}
	encode := func(value any) []byte {
		t.Helper()
		encoded, err := netwire.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	if !bytes.Equal(encode(on), encode(off)) {
		t.Fatal("local setting changed carrier format")
	}
	m := routeManifest(donor, time.Now())
	m.AgentTransport = AgentMTLS
	m.Platform = PlatformWendyOS
	m.Caps = []string{CapabilitySensors}
	baseline := encode(m)
	for _, cfg := range []*TCPConfig{nil, off, {WiFiProvisioningReview: true}, on, on, off} {
		cfg.advertiseWiFiProvisioningReview(&m)
		original := m
		if cfg == on {
			if !slices.Equal(m.Caps, []string{CapabilitySensors, "wifi-provisioning-review"}) {
				t.Fatal("unexpected capabilities", m.Caps)
			}
			original.Caps = original.Caps[:1]
		}
		if !bytes.Equal(encode(original), baseline) {
			t.Fatal("provisioning changed other discovery metadata")
		}
	}
	// A full manifest must stay valid and retain all existing capabilities.
	m.Caps = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"}
	full := encode(m)
	on.advertiseWiFiProvisioningReview(&m)
	if !bytes.Equal(full, encode(m)) {
		t.Fatal("overflowed capability list")
	}
}

type provisioningFixture struct {
	WiFiProvisioningEvidence
	request  WiFiProvisioningRequest
	peer     Identity
	snapshot func() WiFiProvisioningEvidence
	verify   func(context.Context, time.Time) (Identity, error)
	handoff  func(context.Context, WiFiProvisioningPrompt) WiFiEasyConnectReceipt
}

func (f *provisioningFixture) Snapshot() WiFiProvisioningEvidence {
	if f.snapshot != nil {
		return f.snapshot()
	}
	return f.WiFiProvisioningEvidence
}
func (f *provisioningFixture) VerifySessionPeer(ctx context.Context, now time.Time) (Identity, error) {
	if f.verify == nil {
		return Identity{}, errors.New("no protected session")
	}
	return f.verify(ctx, now)
}
func (f *provisioningFixture) HandoffEasyConnect(ctx context.Context, p WiFiProvisioningPrompt) WiFiEasyConnectReceipt {
	return f.handoff(ctx, p)
}
func (f *provisioningFixture) begin(t *testing.T) *WiFiProvisioningReview {
	t.Helper()
	return new(WiFiProvisioningPolicy).Begin(t.Context(), f, f.request)
}

func newProvisioningFixture(t *testing.T) *provisioningFixture {
	t.Helper()
	donor, recipient := testDevices(t)
	now := time.Now().UTC()
	sessionID := uuid.New()
	m := routeManifest(recipient, now)
	m.Platform = PlatformWendyOS
	m.AgentTransport = AgentMTLS
	m.AdmittedUntil = now.Add(time.Minute)
	f := &provisioningFixture{
		WiFiProvisioningEvidence: WiFiProvisioningEvidence{
			SessionID: sessionID, Now: now, ClockTrusted: true,
			Config:                &TCPConfig{BLE: true, WiFiProvisioningReview: true},
			View:                  NodeSnapshot{Self: donor, CapturedAt: now, Devices: []Manifest{m}, Links: []PeerLink{{ID: 1, Device: recipient, ForwardingReady: true}}},
			OwnerProfileShareable: true, OperatorAuthorized: true, AuthorizedRecipient: recipient,
			AuthorityCurrentUntil: now.Add(time.Minute), LocalOwnerAuthorized: true,
			EasyConnectEnrollee: WiFiEasyConnectEnrollee{Recipient: recipient, Platform: PlatformWendyOS, SessionID: sessionID},
		},
		request: WiFiProvisioningRequest{ID: uuid.New(), SessionID: sessionID, IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute), RecipientRequested: true},
		peer:    Identity{Device: recipient, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)},
	}
	f.verify = func(context.Context, time.Time) (Identity, error) { return f.peer, nil }
	f.handoff = func(context.Context, WiFiProvisioningPrompt) WiFiEasyConnectReceipt {
		t.Error("unexpected platform handoff")
		return WiFiEasyConnectReceipt{}
	}
	return f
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
		{"supported_wendy_lite_direct_association_review", func(f *provisioningFixture) {
			f.View.Devices[0].Platform = PlatformLite
			f.EasyConnectEnrollee.Platform = PlatformLite
		}, eligible},
		{"donor_disabled_or_withdrawn", func(f *provisioningFixture) { f.Config.WiFiProvisioningReview = false }, "disabled"},
		{"profile_not_owner_approved_or_shareable", func(f *provisioningFixture) { f.OwnerProfileShareable = false }, "not_eligible"},
		{"operator_not_authorized", func(f *provisioningFixture) { f.OperatorAuthorized = false }, "not_eligible"},
		{"recipient_did_not_consent", func(f *provisioningFixture) { f.request.RecipientRequested = false }, "not_eligible"},
		{"unapproved_recipient_same_tenant", func(f *provisioningFixture) { f.AuthorizedRecipient = meshid.Device{} }, "not_eligible"},
		{"discovery_spoof_or_unenrolled", func(f *provisioningFixture) { f.peer = Identity{} }, "not_eligible"},
		{"wrong_intended_recipient", func(f *provisioningFixture) { f.AuthorizedRecipient = wrong }, "not_eligible"},
		{"cross_tenant", func(f *provisioningFixture) {
			f.peer.Device = foreign
			f.AuthorizedRecipient = foreign
			f.View.Links[0].Device = foreign
		}, "not_eligible"},
		{"revoked_expired_or_offline_unknown", func(f *provisioningFixture) { f.AuthorityCurrentUntil = time.Time{} }, "not_eligible"},
		{"untrusted_or_unknown_clock", func(f *provisioningFixture) { f.ClockTrusted = false }, "not_eligible"},
		{"stale_or_replayed_request", func(f *provisioningFixture) { f.request.ExpiresAt = f.Now }, "expired"},
		{"authenticated_protected_channel_unavailable", func(f *provisioningFixture) { f.verify = nil }, "not_eligible"},
		{"unsupported_platform", func(f *provisioningFixture) { f.EasyConnectEnrollee = WiFiEasyConnectEnrollee{} }, "manual_setup"},
		{"factory_wendy_lite_without_trusted_enrollment", func(f *provisioningFixture) {
			f.View.Devices[0].Platform = PlatformLite
			f.EasyConnectEnrollee = WiFiEasyConnectEnrollee{}
			f.peer = Identity{}
		}, "manual_setup"},
		{"expired_identity", func(f *provisioningFixture) { f.peer.NotAfter = f.Now }, "not_eligible"},
		{"future_identity", func(f *provisioningFixture) { f.peer.NotBefore = f.Now.Add(time.Second) }, "not_eligible"},
		{"stale_authority", func(f *provisioningFixture) { f.AuthorityCurrentUntil = f.Now }, "not_eligible"},
		{"future_request", func(f *provisioningFixture) { f.request.IssuedAt = f.Now.Add(time.Second) }, "not_eligible"},
		{"mismatched_session", func(f *provisioningFixture) { f.request.SessionID = uuid.New() }, "not_eligible"},
		{"unknown_platform", func(f *provisioningFixture) { f.View.Devices[0].Platform = "inert-placeholder" }, "manual_setup"},
		{"discovery_only", func(f *provisioningFixture) { f.View.Links = nil }, "not_eligible"},
		{"verifier_error", func(f *provisioningFixture) {
			f.verify = func(context.Context, time.Time) (Identity, error) { return f.peer, errors.New("inert-placeholder") }
		}, "not_eligible"},
		{"operator_peer", func(f *provisioningFixture) {
			f.peer.Device = operator
			f.AuthorizedRecipient = operator
			f.View.Links[0].Device = operator
		}, "not_eligible"},
		{"stale_link_snapshot", func(f *provisioningFixture) { f.View.CapturedAt = f.request.IssuedAt.Add(-time.Second) }, "not_eligible"},
		{"self_request", func(f *provisioningFixture) { f.View.Self = f.peer.Device }, "not_eligible"},
		{"request_too_long", func(f *provisioningFixture) { f.request.ExpiresAt = f.Now.Add(MaxLease) }, "not_eligible"},
		{"missing_request_id", func(f *provisioningFixture) {
			f.request.ID = uuid.Nil
			f.request.SessionID = uuid.Nil
		}, "not_eligible"},
		{"retiring_link", func(f *provisioningFixture) { f.View.Links[0].Retiring = true }, "not_eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			tc.change(f)
			r := f.begin(t)
			prompt, ok := r.Prompt()
			if ok {
				r.Decide(prompt, true)
			}
			d := r.Status()
			if d.Status != tc.want || r.EligibleFor(f.AuthorizedRecipient) != (tc.want == eligible) || r.EligibleFor(wrong) || r.EligibleFor(foreign) {
				t.Fatalf("got status %q, want %q", d.Status, tc.want)
			}
			audit, err := json.Marshal(d)
			if err != nil || string(audit) != `{"at":"`+f.Now.Format(time.RFC3339Nano)+`","status":"`+tc.want+`"}` {
				t.Fatalf("unexpected audit output %s: %v", audit, err)
			}
		})
	}
}

func TestWiFiProvisioningOneShot(t *testing.T) {
	f := newProvisioningFixture(t)
	var policy WiFiProvisioningPolicy
	r := policy.Begin(t.Context(), f, f.request)
	prompt, ok := r.Prompt()
	if !ok {
		t.Fatal(r.Status())
	}
	var wg sync.WaitGroup
	results := make(chan WiFiProvisioningDecision, 8)
	for range cap(results) {
		wg.Go(func() { results <- r.Decide(prompt, true) })
	}
	wg.Wait()
	close(results)
	var eligible int
	for d := range results {
		if d.Status == eligibleForReview {
			eligible++
		} else if d.Status != "replayed" {
			t.Fatal("duplicate", d)
		}
	}
	if eligible != 1 {
		t.Fatal("expected one eligible review", eligible)
	}
	if d := policy.Begin(t.Context(), f, f.request).Status(); d.Status != "replayed" {
		t.Fatal("repeated request", d)
	}
	// A restart loses the replay table but cannot revive prior consent.
	fresh := f.begin(t)
	if d := fresh.Decide(prompt, true); d.Status != "not_eligible" {
		t.Fatal("reused prompt", d)
	}
}

func TestWiFiProvisioningReviewWindow(t *testing.T) {
	f := newProvisioningFixture(t)
	var policy WiFiProvisioningPolicy
	policy.Begin(t.Context(), f, f.request).Cancel()
	f.Now = f.request.ExpiresAt
	f.View.CapturedAt = f.Now
	f.request.IssuedAt = f.Now
	f.request.ExpiresAt = f.Now.Add(time.Second)
	if d := policy.Begin(t.Context(), f, f.request).Status(); d.Status != "replayed" {
		t.Fatal("extended dates reused consent", d)
	}
	for i := 1; i < maxWiFiProvisioningReviews; i++ {
		if result := policy.consume(uuid.New(), f.request.ExpiresAt, f.Now); result != "" {
			t.Fatal(result)
		}
	}
	if policy.consume(uuid.New(), f.request.ExpiresAt, f.Now) == "" {
		t.Fatal("evicted a live review at capacity")
	}
	later := f.Now.Add(2 * MaxLease)
	if policy.consume(uuid.New(), later.Add(time.Minute), later) != "" || len(policy.seen) != 1 {
		t.Fatal("expired reviews retained")
	}
	if policy.consume(f.request.ID, f.request.ExpiresAt, f.Now) == "" {
		t.Fatal("clock rollback revived a review")
	}
}

// Discovery is useful only for a verified current direct neighbour.
func TestWiFiProvisioningAvailability(t *testing.T) {
	for name, change := range map[string]func(*provisioningFixture){
		"withdrawn":         func(f *provisioningFixture) { f.View.Devices[0].Withdraw = true },
		"unadmitted":        func(f *provisioningFixture) { f.View.Devices[0].AdmittedUntil = time.Time{} },
		"expired":           func(f *provisioningFixture) { f.View.Devices[0].AdmittedUntil = f.Now },
		"non_native":        func(f *provisioningFixture) { f.View.Devices[0].AgentTransport = "" },
		"unknown_platform":  func(f *provisioningFixture) { f.View.Devices[0].Platform = "inert-placeholder" },
		"operator_manifest": func(f *provisioningFixture) { f.View.Devices[0].Owner = &OperatorOwner{} },
		"indirect":          func(f *provisioningFixture) { f.View.Links = nil },
		"other_tenant": func(f *provisioningFixture) {
			f.peer.Device = testDevice(t, testPrincipal(testOtherTenant, testDeviceBID))
			f.View.Links[0].Device = f.peer.Device
		},
		"no_hint": func(f *provisioningFixture) { f.View.Devices[0].Caps = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			f.Config.advertiseWiFiProvisioningReview(&f.View.Devices[0])
			if !f.View.WiFiProvisioningAvailable(f.peer.Device, f.Now) {
				t.Fatal("expected hint")
			}
			change(f)
			if f.View.WiFiProvisioningAvailable(f.peer.Device, f.Now) {
				t.Fatal("stale or unsupported donor discovered")
			}
		})
	}
}

func TestWiFiProvisioningConsentLifetime(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*provisioningFixture, *WiFiProvisioningReview)
		want   string
	}{
		{"cancel", func(_ *provisioningFixture, r *WiFiProvisioningReview) { r.Cancel() }, "cancelled"},
		{"revoke", func(_ *provisioningFixture, r *WiFiProvisioningReview) { r.Revoke() }, "revoked"},
		{"opt_out", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.Config.WiFiProvisioningReview = false }, "disabled"},
		{"lost_owner_approval", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.OwnerProfileShareable = false }, "not_eligible"},
		{"lost_operator", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.OperatorAuthorized = false }, "not_eligible"},
		{"lost_owner", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.LocalOwnerAuthorized = false }, "not_eligible"},
		{"lost_support", func(f *provisioningFixture, _ *WiFiProvisioningReview) {
			f.EasyConnectEnrollee = WiFiEasyConnectEnrollee{}
		}, "manual_setup"},
		{"lost_channel", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.verify = nil }, "not_eligible"},
		{"lost_donor", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.View.Self = meshid.Device{} }, "not_eligible"},
		{"revocation_unknown", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.AuthorityCurrentUntil = time.Time{} }, "not_eligible"},
		{"withdrawn_recipient", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.AuthorizedRecipient = meshid.Device{} }, "not_eligible"},
		{"session_replaced", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.SessionID = uuid.New() }, "not_eligible"},
		{"wrong_peer", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.peer.Device = f.View.Self }, "not_eligible"},
		{"request_expired", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.Now = f.request.ExpiresAt }, "expired"},
		{"clock_rollback", func(f *provisioningFixture, _ *WiFiProvisioningReview) { f.Now = f.Now.Add(-time.Millisecond) }, "not_eligible"},
	} {
		for _, approved := range []bool{false, true} {
			stage := "pending"
			if approved {
				stage = "approved"
			}
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				f := newProvisioningFixture(t)
				r := f.begin(t)
				prompt, ok := r.Prompt()
				if !ok {
					t.Fatal(r.Status())
				}
				if approved && r.Decide(prompt, true).Status != eligibleForReview {
					t.Fatal(r.Status())
				}
				tc.change(f, r)
				if approved && r.Decide(prompt, true).Status != tc.want {
					t.Fatal("duplicate approval ignored changed evidence")
				}
				if d := r.Status(); d.Status != tc.want {
					t.Fatalf("got %q, want %q", d.Status, tc.want)
				}
				if r.Decide(prompt, true).Status != tc.want || r.EligibleFor(prompt.Recipient) {
					t.Fatal("terminal state revived")
				}
			})
		}
	}
}

func TestWiFiProvisioningConsentRaces(t *testing.T) {
	f := newProvisioningFixture(t)
	r := f.begin(t)
	prompt, _ := r.Prompt()
	if r.Decide(prompt, false).Status != "declined" || r.Decide(prompt, true).Status != "declined" {
		t.Fatal("decline must be terminal")
	}
	r = f.begin(t)
	prompt, _ = r.Prompt()
	prompt.Recipient = f.View.Self
	if r.Decide(prompt, true).Status != "not_eligible" {
		t.Fatal("altered consent accepted")
	}

	for _, ending := range []string{"cancelled", "revoked", "expired", "disabled", "not_eligible"} {
		t.Run(ending, func(t *testing.T) {
			f := newProvisioningFixture(t)
			r := f.begin(t)
			prompt, _ := r.Prompt()
			started := make(chan struct{})
			f.verify = func(ctx context.Context, _ time.Time) (Identity, error) {
				close(started)
				switch ending {
				case "cancelled", "revoked":
					<-ctx.Done()
				case "expired":
					f.Now = f.request.ExpiresAt
				case "disabled":
					f.Config.WiFiProvisioningReview = false
				case "not_eligible":
					f.AuthorityCurrentUntil = time.Time{}
				}
				return f.peer, nil
			}
			done := make(chan WiFiProvisioningDecision, 1)
			go func() { done <- r.Decide(prompt, true) }()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("verification did not start")
			}
			if ending == "cancelled" {
				r.Cancel()
			}
			if ending == "revoked" {
				r.Revoke()
			}
			select {
			case d := <-done:
				if d.Status != ending || r.EligibleFor(prompt.Recipient) {
					t.Fatal("stale approval", d)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("verifier blocked cancellation")
			}
		})
	}
}

func TestWiFiProvisioningVerificationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newProvisioningFixture(t)
		r := f.begin(t)
		prompt, _ := r.Prompt()
		f.AuthorityCurrentUntil = f.Now.Add(time.Second)
		f.verify = func(ctx context.Context, _ time.Time) (Identity, error) {
			if until, ok := ctx.Deadline(); !ok || !until.Equal(f.AuthorityCurrentUntil) {
				t.Fatal("verification outlived authority")
			}
			<-ctx.Done()
			return f.peer, nil // Simulate a late positive response.
		}
		if r.Decide(prompt, true).Status != "expired" || r.EligibleFor(prompt.Recipient) {
			t.Fatal("late verification revived consent")
		}
	})
}

func TestWiFiProvisioningExpiryCannotExtend(t *testing.T) {
	f := newProvisioningFixture(t)
	f.AuthorityCurrentUntil = f.Now.Add(time.Second)
	r := f.begin(t)
	prompt, _ := r.Prompt()
	f.AuthorityCurrentUntil = f.request.ExpiresAt
	f.Now = f.Now.Add(time.Second)
	if r.Decide(prompt, true).Status != "expired" {
		t.Fatal("renewal extended a prior consent window")
	}
}

func TestWiFiProvisioningNoSession(t *testing.T) {
	f := newProvisioningFixture(t)
	var policy WiFiProvisioningPolicy
	if policy.Begin(t.Context(), nil, f.request).Status().Status != "not_eligible" {
		t.Fatal("missing session accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.verify = func(context.Context, time.Time) (Identity, error) {
		t.Fatal("verifier accessed after cancellation")
		return Identity{}, nil
	}
	if policy.Begin(ctx, f, f.request).Status().Status != "cancelled" {
		t.Fatal("pre-cancelled request accepted")
	}
}
