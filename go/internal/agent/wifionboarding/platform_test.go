package wifionboarding_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/wifionboarding"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

// The fixtures contain only local status values. No D-Bus connection,
// WendyCom transport, firmware initialization or association is performed.
type fixture struct {
	evidence      localmesh.WiFiProvisioningEvidence
	request       localmesh.WiFiProvisioningRequest
	target        localmesh.WiFiEasyConnectEnrollee
	at            time.Time
	properties    map[string]dbus.Variant
	supplicantDPP bool
	status        *litepb.WendyComNetStatus
	initResult    *int32
	statusErr     error
	calls         int
	during        func()
}

func (f *fixture) Observe() (localmesh.WiFiProvisioningEvidence, wifionboarding.Readiness) {
	if f.properties != nil {
		return f.evidence, wifionboarding.WendyOS(f.target, f.at, f.supplicantDPP, f.properties, f.statusErr)
	}
	return f.evidence, wifionboarding.Lite(f.target, f.at, f.initResult, f.status, f.statusErr)
}

func (f *fixture) VerifySessionPeer(context.Context, time.Time) (localmesh.Identity, error) {
	return localmesh.Identity{Device: f.evidence.AuthorizedRecipient, NotBefore: f.request.IssuedAt, NotAfter: f.request.ExpiresAt}, nil
}

func (f *fixture) HandoffEasyConnect(_ context.Context, p localmesh.WiFiProvisioningPrompt) localmesh.WiFiEasyConnectReceipt {
	f.calls++
	if f.during != nil {
		f.during()
	}
	return localmesh.WiFiEasyConnectReceipt{Prompt: p, Outcome: localmesh.EasyConnectAccepted}
}

func newFixture(t *testing.T, platform string) *fixture {
	t.Helper()
	tenant, err := meshid.ParseTenant(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	device := func() meshid.Device {
		d, err := meshid.ParseDevice(tenant, uuid.NewString())
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	now := time.Now().UTC()
	until := now.Add(time.Minute)
	session, donor, peer := uuid.New(), device(), device()
	target := localmesh.WiFiEasyConnectEnrollee{Recipient: peer, Platform: platform, SessionID: session}
	f := &fixture{
		at: now, target: target,
		request: localmesh.WiFiProvisioningRequest{ID: uuid.New(), SessionID: session, IssuedAt: now, ExpiresAt: until, RecipientRequested: true},
		evidence: localmesh.WiFiProvisioningEvidence{
			SessionID: session, Now: now, ClockTrusted: true, OwnerProfileShareable: true,
			OperatorAuthorized: true, LocalOwnerAuthorized: true, AuthorityCurrentUntil: until,
			AuthorizedRecipient: peer, EasyConnectEnrollee: target,
			Config: &localmesh.TCPConfig{BLE: true, WiFiProvisioningReview: true},
			View: localmesh.NodeSnapshot{
				Self: donor, CapturedAt: now,
				Links:   []localmesh.PeerLink{{ID: 1, Device: peer, ForwardingReady: true}},
				Devices: []localmesh.Manifest{{Device: peer.UUID(), Platform: platform, AgentTransport: localmesh.AgentMTLS, AgentPort: 443, AdmittedUntil: until}},
			},
		},
	}
	if platform == localmesh.PlatformWendyOS {
		f.properties = map[string]dbus.Variant{"WirelessEnabled": dbus.MakeVariant(true), "WirelessHardwareEnabled": dbus.MakeVariant(true)}
		f.supplicantDPP = true
	} else {
		// Exercise the real NET_GET protobuf, including its zero-value defaults.
		wire, err := proto.Marshal(&litepb.WendyComNetStatus{WifiSupported: true, State: litepb.WendyComNetState_WENDY_COM_NET_RUNNING})
		if err != nil {
			t.Fatal(err)
		}
		f.status = new(litepb.WendyComNetStatus)
		if err := proto.Unmarshal(wire, f.status); err != nil {
			t.Fatal(err)
		}
		f.initResult = new(int32)
	}
	return f
}

func TestPlatformConsent(t *testing.T) {
	for _, platform := range []string{localmesh.PlatformWendyOS, localmesh.PlatformLite} {
		for _, approve := range []bool{true, false} {
			name := "decline"
			if approve {
				name = "approve"
			}
			t.Run(platform+"/"+name, func(t *testing.T) {
				f := newFixture(t, platform)
				var policy localmesh.WiFiProvisioningPolicy
				r := wifionboarding.Begin(t.Context(), &policy, f, f.request)
				p, ok := r.Prompt()
				if !ok || p.Recipient != f.target.Recipient || p.Platform != platform || r.EligibleFor(p.Recipient) {
					t.Fatal("missing owner consent gate")
				}
				r.Decide(p, approve)
				if f.calls != 0 || r.EligibleFor(p.Recipient) != approve {
					t.Fatal("unexpected owner decision")
				}
				d := r.Handoff(p)
				if approve {
					if d.Status != "handoff_succeeded" || f.calls != 1 {
						t.Fatal("missing synthetic handoff", d.Status)
					}
				} else if d.Status != "declined" || f.calls != 0 {
					t.Fatal("decline ignored")
				}
				if wifionboarding.Begin(t.Context(), &policy, f, f.request).Status().Status != "replayed" {
					t.Fatal("request reused")
				}
			})
		}
	}
}

func TestPlatformManualSetup(t *testing.T) {
	const os, lite = localmesh.PlatformWendyOS, localmesh.PlatformLite
	for _, tc := range []struct {
		name, platform string
		change         func(*fixture)
	}{
		{"no_radio", os, func(f *fixture) { delete(f.properties, "WirelessHardwareEnabled") }},
		{"software_disabled", os, func(f *fixture) { f.properties["WirelessEnabled"] = dbus.MakeVariant(false) }},
		{"hardware_disabled", os, func(f *fixture) { f.properties["WirelessHardwareEnabled"] = dbus.MakeVariant(false) }},
		{"untyped", os, func(f *fixture) { f.properties["WirelessEnabled"] = dbus.MakeVariant("true") }},
		{"no_supplicant_dpp", os, func(f *fixture) { f.supplicantDPP = false }},
		{"dbus_error", os, func(f *fixture) { f.statusErr = errors.New("fixture status unavailable") }},
		{"net_get_error_with_data", lite, func(f *fixture) { f.statusErr = errors.New("fixture status rejected") }},
		{"no_net_get", lite, func(f *fixture) { f.status = nil }},
		{"no_wifi", lite, func(f *fixture) { f.status.WifiSupported = false }},
		{"starting", lite, func(f *fixture) { f.status.State = litepb.WendyComNetState_WENDY_COM_NET_STARTING }},
		{"restarting", lite, func(f *fixture) { f.status.Restarting = true }},
		{"error", lite, func(f *fixture) { f.status.ErrorCode = 1 }},
		{"init_unknown", lite, func(f *fixture) { f.initResult = nil }},
		{"init_failed", lite, func(f *fixture) { *f.initResult = -1 }},
		{"no_independent_enrollee", lite, func(f *fixture) { f.evidence.EasyConnectEnrollee = localmesh.WiFiEasyConnectEnrollee{} }},
		{"wrong_platform", os, func(f *fixture) { f.target.Platform = lite }},
		{"wrong_recipient", lite, func(f *fixture) { f.target.Recipient = f.evidence.View.Self }},
		{"prior_session", os, func(f *fixture) { f.target.SessionID = uuid.New() }},
		{"before_request", lite, func(f *fixture) { f.at = f.at.Add(-time.Second) }},
		{"future", os, func(f *fixture) { f.at = f.at.Add(time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.platform)
			tc.change(f)
			r := wifionboarding.Begin(t.Context(), new(localmesh.WiFiProvisioningPolicy), f, f.request)
			if p, ok := r.Prompt(); ok || r.Handoff(p).Status != "manual_setup" || f.calls != 0 {
				t.Fatal("unsupported observation authorized a handoff")
			}
		})
	}
}

func TestPlatformMissingBoundary(t *testing.T) {
	f := newFixture(t, localmesh.PlatformWendyOS)
	var policy localmesh.WiFiProvisioningPolicy
	if wifionboarding.Begin(t.Context(), &policy, nil, f.request).Status().Status != "not_eligible" {
		t.Fatal("absent session accepted")
	}
	source := struct{ wifionboarding.Source }{f}
	if wifionboarding.Begin(t.Context(), &policy, source, f.request).Status().Status != "manual_setup" {
		t.Fatal("radio implied onboarding support")
	}
}

func TestPlatformApprovalInvalidated(t *testing.T) {
	const os, lite = localmesh.PlatformWendyOS, localmesh.PlatformLite
	for _, tc := range []struct {
		name, platform, status string
		calls                  int
		change                 func(*fixture)
	}{
		{"radio_disabled", os, "manual_setup", 0, func(f *fixture) { f.properties["WirelessEnabled"] = dbus.MakeVariant(false) }},
		{"restart_during_handoff", lite, "manual_setup", 1, func(f *fixture) { f.during = func() { f.status.Restarting = true } }},
		{"previous_view", os, "manual_setup", 0, func(f *fixture) {
			f.evidence.Now = f.at.Add(time.Second)
			f.evidence.View.CapturedAt = f.evidence.Now
		}},
		{"owner_withdrawal", lite, "not_eligible", 0, func(f *fixture) { f.evidence.LocalOwnerAuthorized = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.platform)
			r := wifionboarding.Begin(t.Context(), new(localmesh.WiFiProvisioningPolicy), f, f.request)
			p, ok := r.Prompt()
			if !ok || r.Decide(p, true).Status != "eligible_for_direct_provisioning_review" {
				t.Fatal("missing approval")
			}
			tc.change(f)
			if d := r.Handoff(p); d.Status != tc.status || f.calls != tc.calls {
				t.Fatal("stale approval survived change", d.Status, f.calls)
			}
		})
	}
}
