package agentupgrade

import (
	"context"
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Verdict is the agent supervisor's word on one uploaded agent.
type Verdict struct {
	// Supervised is false on a device without the supervisor: nothing to wait for.
	Supervised bool
	Approved   bool
	// Running is the version the device runs now, and Role where it came from.
	Running string
	Role    agentpb.AgentRole
	Reason  string
}

// RejectedError lets each caller choose to stop or to go on with the
// agent the device fell back to.
type RejectedError struct{ Verdict Verdict }

// AgentVerdictPrefix starts every message that reports the device's verdict
// on a new agent; it is the device's own text, not a connection error.
const AgentVerdictPrefix = "the new agent failed its checks: "

func (e *RejectedError) Error() string {
	from := "the OS image"
	if e.Verdict.Role != agentpb.AgentRole_AGENT_ROLE_IMAGE {
		from = "/data"
	}
	return fmt.Sprintf(AgentVerdictPrefix+"%s; the device went back to agent %s from %s", e.Verdict.Reason, e.Verdict.Running, from)
}

// checkRefusalPrefix starts the agent's refusal of an upload that failed the
// supervisor's checks before anything switched (supervised_update.go).
const checkRefusalPrefix = "new agent failed its checks: "

// CheckRefusedError: the device refused the upload outright and still
// runs the agent it had, so a routine update can go on without it.
type CheckRefusedError struct{ Reason string }

func (e *CheckRefusedError) Error() string {
	return AgentVerdictPrefix + e.Reason
}

// UpdatesPausedError: the supervisor takes no agent update right now, while
// updates are paused or a trial runs. The device keeps its agent.
type UpdatesPausedError struct{ Reason string }

func (e *UpdatesPausedError) Error() string { return e.Reason }

// agentUpdatesPausedPrefixes start the agent's refusals in refuseUpdates
// (supervised_update.go).
var agentUpdatesPausedPrefixes = []string{"agent updates are off", "an agent update is being verified"}

const (
	// Covers a hung trial's deadline, its stop and the sweep of its leftovers,
	// before the previous agent starts.
	DefaultVerdictTimeout = 7 * time.Minute
	DefaultVerdictPoll    = 2 * time.Second
	// An agent that staged the upload names it until it exits, so one that
	// keeps naming another never got it; the grace covers its upload check.
	DefaultUnknownUploadGrace = 30 * time.Second
)

// VerdictOptions controls supervisor polling. Zero values select production defaults.
type VerdictOptions struct {
	Timeout, PollInterval, UnknownUploadGrace time.Duration
	// Waiting runs once if the supervisor needs more time.
	Waiting func()
}

// AwaitVerdict waits for the supervisor's verdict on uploadedSHA. Each poll
// is also the remote confirm the trial waits for, so it uses the upload's path.
func AwaitVerdict(ctx context.Context, conn *grpcclient.AgentConnection, reconnect func(context.Context) (*grpcclient.AgentConnection, error), uploadedSHA string, opts VerdictOptions) (Verdict, *grpcclient.AgentConnection, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultVerdictTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultVerdictPoll
	}
	if opts.UnknownUploadGrace <= 0 {
		opts.UnknownUploadGrace = DefaultUnknownUploadGrace
	}
	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	var last Verdict
	var unknownSince time.Time
	announced := false
	for {
		if err := ctx.Err(); err != nil {
			return last, conn, err
		}
		if conn != nil {
			callCtx, callCancel := context.WithTimeout(waitCtx, 10*time.Second)
			resp, err := conn.AgentService.GetAgentVersion(callCtx, &agentpb.GetAgentVersionRequest{})
			callCancel()
			switch {
			case err != nil:
				_ = conn.Close()
				conn = nil
			case resp.GetSupervision() == nil:
				return Verdict{Running: resp.GetVersion()}, conn, nil
			default:
				sup := resp.GetSupervision()
				last = Verdict{Supervised: true, Running: resp.GetVersion(), Role: sup.GetRole(), Reason: sup.GetReason()}
				// A verdict about an earlier upload is not this one's.
				switch {
				case sup.GetUpdateSha256() == uploadedSHA:
					unknownSince = time.Time{}
					switch sup.GetUpdateState() {
					case agentpb.AgentUpdateState_AGENT_UPDATE_STATE_APPROVED:
						// An earlier approval of this sha says nothing while another binary runs.
						if bin := resp.GetBinarySha256(); bin != "" && bin != uploadedSHA {
							break
						}
						last.Approved = true
						return last, conn, nil
					case agentpb.AgentUpdateState_AGENT_UPDATE_STATE_REJECTED:
						return last, conn, &RejectedError{Verdict: last}
					}
				case unknownSince.IsZero():
					unknownSince = time.Now()
				case time.Since(unknownSince) >= opts.UnknownUploadGrace:
					return last, conn, fmt.Errorf("the device has no record of the new agent, so the upload did not reach it (did the device restart?); it runs %s. Run the update again", last.Running)
				}
				if !announced && opts.Waiting != nil {
					announced = true
					opts.Waiting()
				}
			}
		}
		if err := SleepContext(waitCtx, opts.PollInterval); err != nil {
			if ctx.Err() != nil {
				return last, conn, ctx.Err()
			}
			return last, conn, fmt.Errorf("the device did not decide on the new agent within %s; it runs %s", opts.Timeout, last.Running)
		}
		if conn == nil {
			if c, err := reconnect(waitCtx); err == nil {
				conn = c
			}
		}
	}
}
