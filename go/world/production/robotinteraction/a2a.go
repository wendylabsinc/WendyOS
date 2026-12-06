package robotinteraction

import (
	"context"
	"encoding/json"

	"github.com/wendylabsinc/wendy/go/internal/cli/a2a"
	"github.com/wendylabsinc/wendy/go/world/production/jws"
)

// EncodeA2A uses the existing authenticated A2A task path. The destination
// adapter still binds its authenticated peer identity to Offer's actor argument.
func EncodeA2A(ctx context.Context, r Request) (a2a.SendRequest, error) {
	if r.Validate() != nil {
		return a2a.SendRequest{}, ErrRefused
	}
	raw, e := json.Marshal(r)
	if e != nil || len(raw) > MaxRequestBytes {
		return a2a.SendRequest{}, ErrRefused
	}
	req := a2a.SendRequest{Message: a2a.Message{MessageID: r.ID, ContextID: r.Generation, Role: "ROLE_USER", Parts: []a2a.Part{{Text: string(raw)}}}}
	req.Configuration.ReturnImmediately = true
	req.Metadata = map[string]any{a2a.DelegationDepthKey: a2a.DelegationDepth(ctx) + 1}
	return req, nil
}

func DecodePrompt(prompt string) (Request, error) {
	var r Request
	if len(prompt) > MaxRequestBytes || jws.DecodeStrict([]byte(prompt), &r) != nil || r.Validate() != nil {
		return r, ErrRefused
	}
	return r, nil
}

func (s State) A2AState() string {
	switch s.Phase {
	case Offered:
		return a2a.Submitted
	case Completed:
		return a2a.Completed
	case Rejected:
		return a2a.Rejected
	case Canceled:
		return a2a.Canceled
	case Expired:
		return a2a.Failed
	default:
		return a2a.Working
	}
}

// Handler adapts the protocol to agentservice's text task executor. Decide is
// local admission policy, not a remote capability assertion. This handler plans
// rendezvous only; the physical controller consumes the resulting bounded goal.
type Handler struct {
	Manager *Manager
	RobotID string
	Decide  func(context.Context, Request) (accept bool, reason string)
}

// ExecutorForPeer binds a commissioned sender identity supplied by the existing
// authenticated transport. A service-wide bearer token shared by several peers
// cannot establish which peer sent a task: use a peer-specific endpoint/token or
// pass the identity from a transport that authenticates individual peers.
func (h Handler) ExecutorForPeer(authenticatedSender string) (func(context.Context, string) (string, error), error) {
	if h.Manager == nil || !bounded(h.RobotID) || !bounded(authenticatedSender) || h.Decide == nil {
		return nil, ErrRefused
	}
	if _, ok := h.Manager.robots[authenticatedSender]; !ok {
		return nil, ErrRefused
	}
	if _, ok := h.Manager.robots[h.RobotID]; !ok {
		return nil, ErrRefused
	}
	return func(ctx context.Context, prompt string) (string, error) {
		r, e := DecodePrompt(prompt)
		if e != nil || r.ToID != h.RobotID {
			return "", ErrRefused
		}
		s, e := h.Manager.Offer(ctx, authenticatedSender, r)
		if e != nil {
			return "", e
		}
		if s.Phase == Offered {
			accept, reason := h.Decide(ctx, r)
			if !accept {
				if !bounded(reason) {
					reason = "local admission policy refused"
				}
				s, e = h.Manager.Reject(ctx, h.RobotID, r.ID, reason)
			} else {
				s, e = h.Manager.Accept(ctx, h.RobotID, r.ID)
			}
			if e != nil {
				return "", e
			}
		}
		if s.Phase == Accepted || s.Phase == Approaching {
			s, e = h.Manager.Plan(ctx, h.RobotID, r.ID)
			if e != nil {
				return "", e
			}
		}
		result := struct {
			Stage           string `json:"stage"`
			State           State  `json:"state"`
			HelpCompleted   bool   `json:"help_completed"`
			ItemTransferred bool   `json:"item_transferred"`
		}{Stage: "rendezvous_plan", State: s, HelpCompleted: s.Request.Kind == Help && s.Phase == Completed, ItemTransferred: s.Request.Kind == Handoff && s.Phase == Completed && s.CustodyRobotID != ""}
		raw, e := json.Marshal(result)
		return string(raw), e
	}, nil
}
