package localmesh

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

// These tests exercise a local acknowledgement only. No platform adapter,
// Wi-Fi data or radio is involved.
func approvedWiFiReview(t *testing.T, f *provisioningFixture) (*WiFiProvisioningReview, WiFiProvisioningPrompt) {
	t.Helper()
	r := f.begin(t)
	p, ok := r.Prompt()
	if !ok || r.Decide(p, true).Status != eligibleForReview {
		t.Fatal("missing approval", r.Status())
	}
	return r, p
}

func TestWiFiProvisioningPlatformCapability(t *testing.T) {
	f := newProvisioningFixture(t)
	// Even a reported enrollee needs the optional local handoff interface.
	session := struct{ WiFiProvisioningSession }{f}
	r := new(WiFiProvisioningPolicy).Begin(t.Context(), session, f.request)
	if _, ok := r.Prompt(); ok || r.Status().Status != "manual_setup" {
		t.Fatal("missing adapter must fall back")
	}
	for name, change := range map[string]func(*provisioningFixture){
		"no_local_owner":  func(f *provisioningFixture) { f.LocalOwnerAuthorized = false },
		"wrong_recipient": func(f *provisioningFixture) { f.EasyConnectEnrollee.Recipient = f.View.Self },
		"wrong_session":   func(f *provisioningFixture) { f.EasyConnectEnrollee.SessionID = uuid.New() },
		"wrong_platform":  func(f *provisioningFixture) { f.EasyConnectEnrollee.Platform = PlatformLite },
	} {
		t.Run(name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			change(f)
			r := f.begin(t)
			if p, ok := r.Prompt(); ok || r.Handoff(p).Status != "not_eligible" {
				t.Fatal("unverified capability reached consent")
			}
		})
	}
}

func TestWiFiProvisioningHandoffRequiresConsent(t *testing.T) {
	f := newProvisioningFixture(t)
	r := f.begin(t)
	p, _ := r.Prompt()
	if r.Handoff(p).Status != "not_eligible" {
		t.Fatal("pending prompt acted as approval")
	}
	for _, tc := range []struct {
		name   string
		change func(*provisioningFixture, *WiFiProvisioningPrompt)
		want   string
	}{
		{"recipient", func(f *provisioningFixture, p *WiFiProvisioningPrompt) { p.Recipient = f.View.Self }, "not_eligible"},
		{"new_prompt", func(_ *provisioningFixture, p *WiFiProvisioningPrompt) { p.id = uuid.New() }, "not_eligible"},
		{"expired", func(f *provisioningFixture, _ *WiFiProvisioningPrompt) { f.Now = f.request.ExpiresAt }, "expired"},
		{"no_longer_ready", func(f *provisioningFixture, _ *WiFiProvisioningPrompt) {
			f.EasyConnectEnrollee = WiFiEasyConnectEnrollee{}
		}, "manual_setup"},
		{"changed_platform", func(f *provisioningFixture, _ *WiFiProvisioningPrompt) {
			f.View.Devices[0].Platform = PlatformLite
			f.EasyConnectEnrollee.Platform = PlatformLite
		}, "not_eligible"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			r, p := approvedWiFiReview(t, f)
			tc.change(f, &p)
			if d := r.Handoff(p); d.Status != tc.want {
				t.Fatal(d)
			}
		})
	}
}

func TestWiFiProvisioningHandoffReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome WiFiEasyConnectOutcome
		change  func(*provisioningFixture, *WiFiProvisioningPrompt)
		want    string
	}{
		{"accepted", EasyConnectAccepted, nil, "handoff_succeeded"},
		{"failed", EasyConnectFailed, nil, "handoff_failed"},
		{"cancelled", EasyConnectCancelled, nil, "cancelled"},
		{"unsupported", EasyConnectUnavailable, nil, "manual_setup"},
		{"unknown", 255, nil, "handoff_failed"},
		{"other_recipient", EasyConnectAccepted, func(f *provisioningFixture, p *WiFiProvisioningPrompt) { p.Recipient = f.View.Self }, "handoff_failed"},
		{"other_request", EasyConnectAccepted, func(_ *provisioningFixture, p *WiFiProvisioningPrompt) { p.id = uuid.New() }, "handoff_failed"},
		{"session_changed", EasyConnectAccepted, func(f *provisioningFixture, _ *WiFiProvisioningPrompt) { f.SessionID = uuid.New() }, "not_eligible"},
		{"withdrawn", EasyConnectAccepted, func(f *provisioningFixture, _ *WiFiProvisioningPrompt) { f.LocalOwnerAuthorized = false }, "not_eligible"},
		{"revocation_unknown", EasyConnectAccepted, func(f *provisioningFixture, _ *WiFiProvisioningPrompt) { f.AuthorityCurrentUntil = time.Time{} }, "not_eligible"},
		{"expired", EasyConnectAccepted, func(f *provisioningFixture, _ *WiFiProvisioningPrompt) { f.Now = f.request.ExpiresAt }, "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProvisioningFixture(t)
			r, p := approvedWiFiReview(t, f)
			calls := 0
			f.handoff = func(_ context.Context, got WiFiProvisioningPrompt) WiFiEasyConnectReceipt {
				calls++
				if got != p {
					t.Fatal("wrong target")
				}
				if tc.change != nil {
					tc.change(f, &got)
				}
				return WiFiEasyConnectReceipt{Prompt: got, Outcome: tc.outcome}
			}
			d := r.Handoff(p)
			if d.Status != tc.want || r.Status() != d || r.EligibleFor(p.Recipient) {
				t.Fatal("unexpected final state", d)
			}
			if r.Decide(p, true).Status == "handoff_succeeded" || r.Handoff(p).Status == "handoff_succeeded" || calls != 1 {
				t.Fatal("handoff replay")
			}
			audit, err := json.Marshal(d)
			if err != nil || string(audit) != `{"at":"`+f.Now.Format(time.RFC3339Nano)+`","status":"`+tc.want+`"}` {
				t.Fatal("unexpected audit fields")
			}
		})
	}
}

func TestWiFiProvisioningHandoffInterruption(t *testing.T) {
	for _, end := range []string{"cancelled", "revoked", "expired"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newProvisioningFixture(t)
				f.AuthorityCurrentUntil = f.Now.Add(time.Second)
				r, p := approvedWiFiReview(t, f)
				calls := 0
				f.handoff = func(ctx context.Context, got WiFiProvisioningPrompt) WiFiEasyConnectReceipt {
					calls++
					<-ctx.Done()
					return WiFiEasyConnectReceipt{Prompt: got, Outcome: EasyConnectAccepted}
				}
				done := make(chan WiFiProvisioningDecision, 1)
				go func() { done <- r.Handoff(p) }()
				synctest.Wait()
				if r.Status().Status != "handing_off" || r.EligibleFor(p.Recipient) ||
					r.Decide(p, true).Status != "replayed" || r.Handoff(p).Status != "replayed" {
					t.Fatal("handoff should be observable and single-use")
				}
				switch end {
				case "cancelled":
					r.Cancel()
				case "revoked":
					r.Revoke()
				case "expired":
					time.Sleep(time.Second) // Virtual clock. The evidence clock is deliberately frozen.
				}
				if d := <-done; d.Status != end || calls != 1 || r.Status() != d {
					t.Fatal("late receipt changed the result", d)
				}
			})
		})
	}
}
