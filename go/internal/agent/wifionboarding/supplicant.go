package wifionboarding

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

// DPPReservation describes one owner-reserved, idle wpa_supplicant 2.12
// instance on the enrollee. It must stay exclusive through cleanup. Both
// starting and stopping DPP can interrupt other users of a shared interface.
// ReportOnly requires dpp_config_processing=0 and an isolated fixture.
//
// Own and Peer are existing local bootstrap record numbers. The owner binds
// them to this request outside Wendy Net. Request is the command/reply side
// of wpa_ctrl_request only. It must honor ctx and isolate replies so a
// late start acknowledgement cannot acknowledge a stop. Never attach a
// monitor. Raw events can contain configuration data. Only the fixture
// supplies an exclusive channel of fresh, status-only events.
type DPPReservation struct {
	Target                localmesh.WiFiEasyConnectEnrollee
	RequestID             uuid.UUID
	Exclusive, ReportOnly bool
	Own, Peer             int32
	Request               func(context.Context, string) (string, error)
	Events                <-chan DPPEvent
}

// DPPEvent retains only the initiator and numeric references from
// DPP-AUTH-SUCCESS, or the DPP-CONF-RECEIVED indication. The latter carries
// no transaction identifier. Other terminal outcomes map to the zero value.
type DPPEvent struct {
	Initiator      bool
	Own, Peer      int32
	ConfigReceived bool
}

// BeginWendyOSDPP applies the same local consent policy as Begin. The
// command path is private to the review and cannot run before approval.
func BeginWendyOSDPP(ctx context.Context, policy *localmesh.WiFiProvisioningPolicy, source Source, req localmesh.WiFiProvisioningRequest, dpp DPPReservation) *localmesh.WiFiProvisioningReview {
	if source == nil {
		return policy.Begin(ctx, nil, req)
	}
	s := session{source}
	if !dpp.Exclusive || !dpp.ReportOnly || dpp.Target.Platform != localmesh.PlatformWendyOS ||
		dpp.RequestID != req.ID || dpp.Target.SessionID != req.SessionID ||
		dpp.Own <= 0 || dpp.Peer <= 0 || dpp.Own == dpp.Peer || dpp.Request == nil || dpp.Events == nil {
		return policy.Begin(ctx, s, req)
	}
	return policy.Begin(ctx, supplicantSession{s, dpp}, req)
}

type supplicantSession struct {
	session
	dpp DPPReservation
}

func (s supplicantSession) Snapshot() localmesh.WiFiProvisioningEvidence {
	e := s.session.Snapshot()
	if e.EasyConnectEnrollee != s.dpp.Target {
		e.EasyConnectEnrollee = localmesh.WiFiEasyConnectEnrollee{}
	}
	return e
}

func (s supplicantSession) HandoffEasyConnect(ctx context.Context, p localmesh.WiFiProvisioningPrompt) (r localmesh.WiFiEasyConnectReceipt) {
	r.Prompt = p
	d := s.dpp
	// A pending or closed event channel cannot identify a fresh transaction.
	select {
	case <-d.Events:
		return r
	default:
	}
	if ctx.Err() != nil {
		return r
	}
	cmd := fmt.Sprintf("DPP_AUTH_INIT peer=%d own=%d role=enrollee", d.Peer, d.Own)
	reply, err := d.Request(ctx, cmd)
	if err == nil && reply == "UNKNOWN COMMAND\n" {
		r.Outcome = localmesh.EasyConnectUnavailable
		return r
	}
	// A lost start acknowledgement leaves the outcome uncertain. Stop on
	// the same reserved instance even after cancellation or expiry.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if ack, err := d.Request(cleanup, "DPP_STOP_LISTEN"); err != nil || cleanup.Err() != nil || ack != "OK\n" {
			r.Outcome = localmesh.EasyConnectFailed
		}
	}()
	if err != nil || reply != "OK\n" {
		return r
	}
	// OK only acknowledges initiation. Match the initiator and both handles
	// before accepting the receipt. It cannot establish connectivity.
	for _, want := range []DPPEvent{{Initiator: true, Own: d.Own, Peer: d.Peer}, {ConfigReceived: true}} {
		select {
		case <-ctx.Done():
			return r
		case got := <-d.Events:
			if got != want {
				return r
			}
		}
	}
	r.Outcome = localmesh.EasyConnectAccepted
	return r
}
