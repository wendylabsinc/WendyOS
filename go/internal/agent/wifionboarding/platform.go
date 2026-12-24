// Package wifionboarding adapts non-secret platform status to the local
// owner consent policy. It opens no bus or radio and receives no network
// profile. Only synthetic tests supply a supplicant control endpoint.
package wifionboarding

import (
	"context"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

// Readiness records only prerequisites for one enrollee. It cannot supply
// permission or establish that the recipient joined a network.
type Readiness struct {
	target   localmesh.WiFiEasyConnectEnrollee
	observed time.Time
}

// WendyOS checks the two boolean org.freedesktop.NetworkManager properties
// and independent CONFIG_DPP build evidence from the recipient's image.
// An enabled radio alone does not imply Easy Connect support.
func WendyOS(target localmesh.WiFiEasyConnectEnrollee, observed time.Time, supplicantDPP bool, properties map[string]dbus.Variant, err error) Readiness {
	if err != nil || target.Platform != localmesh.PlatformWendyOS || !supplicantDPP ||
		properties["WirelessEnabled"].Value() != true ||
		properties["WirelessHardwareEnabled"].Value() != true {
		return Readiness{}
	}
	return Readiness{target: target, observed: observed}
}

// Lite checks WendyCom NET_GET and a separately observed ESP-IDF
// esp_supp_dpp_init result. A missing result must be distinct from ESP_OK
// (zero). No WendyCom field currently attests to DPP initialization.
// GetNetStatus may return diagnostics alongside an error. Discard both.
func Lite(target localmesh.WiFiEasyConnectEnrollee, observed time.Time, dppInitResult *int32, status *litepb.WendyComNetStatus, err error) Readiness {
	if err != nil || target.Platform != localmesh.PlatformLite || !status.GetWifiSupported() ||
		status.GetState() != litepb.WendyComNetState_WENDY_COM_NET_RUNNING ||
		status.GetRestarting() || status.GetErrorCode() != 0 ||
		dppInitResult == nil || *dppInitResult != 0 {
		return Readiness{}
	}
	return Readiness{target: target, observed: observed}
}

// Source observes the platform after capturing the current authenticated
// session view, then records Now. VerifySessionPeer must follow the localmesh
// WiFiProvisioningSession contract. Only synthetic tests supply these inputs.
type Source interface {
	Observe() (localmesh.WiFiProvisioningEvidence, Readiness)
	VerifySessionPeer(context.Context, time.Time) (localmesh.Identity, error)
}

// Begin uses the existing policy for owner approval and replay tracking.
// A source without an independent local Easy Connect handoff stays on the
// manual path even when all radio prerequisites are present.
func Begin(ctx context.Context, policy *localmesh.WiFiProvisioningPolicy, source Source, req localmesh.WiFiProvisioningRequest) *localmesh.WiFiProvisioningReview {
	if source == nil {
		return policy.Begin(ctx, nil, req)
	}
	s := session{Source: source}
	if platform, ok := source.(localmesh.WiFiEasyConnect); ok {
		return policy.Begin(ctx, struct {
			session
			localmesh.WiFiEasyConnect
		}{s, platform}, req)
	}
	return policy.Begin(ctx, s, req)
}

type session struct{ Source }

// Snapshot can only remove readiness. Require a new observation for each
// refreshed view. The policy also rejects views older than the request.
func (s session) Snapshot() localmesh.WiFiProvisioningEvidence {
	e, ready := s.Observe()
	if ready.target != e.EasyConnectEnrollee || ready.observed.IsZero() ||
		ready.observed.Before(e.View.CapturedAt) || ready.observed.After(e.Now) {
		e.EasyConnectEnrollee = localmesh.WiFiEasyConnectEnrollee{}
	}
	return e
}
