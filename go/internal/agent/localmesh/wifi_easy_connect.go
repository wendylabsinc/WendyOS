package localmesh

import (
	"context"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// WiFiEasyConnectEnrollee is a trusted local observation for one session.
// Report the zero value unless this exact device has a ready DPP enrollee
// and a supported owner-controlled setup path. A radio, SDK or signed
// platform name alone cannot establish support.
type WiFiEasyConnectEnrollee struct {
	Recipient meshid.Device
	SessionID uuid.UUID
	Platform  string
}

// WiFiEasyConnect is an optional in-process boundary on the verified
// session. Only synthetic tests supply a platform reservation. No network
// identifier, bootstrap data, credentials or raw output cross the boundary.
// Implementations must honor ctx and permit concurrent session checks.
type WiFiEasyConnect interface {
	HandoffEasyConnect(ctx context.Context, prompt WiFiProvisioningPrompt) WiFiEasyConnectReceipt
}

// A receipt acknowledges one local handoff. It cannot prove association.
type WiFiEasyConnectReceipt struct {
	Prompt  WiFiProvisioningPrompt
	Outcome WiFiEasyConnectOutcome
}

type WiFiEasyConnectOutcome uint8

const (
	EasyConnectFailed WiFiEasyConnectOutcome = iota
	EasyConnectAccepted
	EasyConnectCancelled
	EasyConnectUnavailable
)

const (
	handingOff       = "handing_off"
	handoffSucceeded = "handoff_succeeded"
	handoffFailed    = "handoff_failed"
)

// Handoff consumes a single owner approval. It releases the lock while the
// platform responds so status, withdrawal and cancellation remain available.
func (r *WiFiProvisioningReview) Handoff(prompt WiFiProvisioningPrompt) WiFiProvisioningDecision {
	r.mu.Lock()
	if d := r.prepareHandoff(prompt); d.Status != handingOff {
		r.mu.Unlock()
		return d
	}
	platform := r.onboarding
	ctx, cancel := context.WithTimeout(r.ctx, r.until.Sub(r.decision.At))
	r.mu.Unlock()
	defer cancel()

	var receipt WiFiEasyConnectReceipt
	if ctx.Err() == nil {
		receipt = platform.HandoffEasyConnect(ctx, prompt)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if d := r.refresh(); d.Status != handingOff {
		return d
	}
	if ctx.Err() == context.DeadlineExceeded {
		return r.finish("expired")
	}
	if receipt.Prompt != r.prompt {
		return r.finish(handoffFailed)
	}
	switch receipt.Outcome {
	case EasyConnectAccepted:
		return r.finish(handoffSucceeded)
	case EasyConnectCancelled:
		return r.finish("cancelled")
	case EasyConnectUnavailable:
		return r.finish("manual_setup")
	default:
		return r.finish(handoffFailed)
	}
}

// Called under r.mu. A duplicate call must never restart a pending handoff
// or return an earlier successful receipt as the result of a new operation.
func (r *WiFiProvisioningReview) prepareHandoff(prompt WiFiProvisioningPrompt) WiFiProvisioningDecision {
	switch r.decision.Status {
	case handingOff, handoffSucceeded, handoffFailed:
		return WiFiProvisioningDecision{At: r.decision.At, Status: "replayed"}
	case pendingConsent, eligibleForReview:
		if d := r.refresh(); d.Status != eligibleForReview {
			if d.Status == pendingConsent {
				return r.finish("not_eligible")
			}
			return d
		}
		if prompt != r.prompt {
			return r.finish("not_eligible")
		}
		r.decision.Status = handingOff
	}
	return r.decision
}
