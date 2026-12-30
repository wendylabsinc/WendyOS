package projectready

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

var (
	// ErrAppCrashed indicates termination or a restart during startup.
	ErrAppCrashed = errors.New("app crashed")
	// ErrReadinessTimeout indicates missing evidence of a stable, ready app.
	ErrReadinessTimeout = errors.New("readiness timed out")
)

type failure struct {
	kind    error
	message string
}

func (e *failure) Error() string { return e.message }
func (e *failure) Unwrap() error { return e.kind }

func failuref(kind error, format string, args ...any) error {
	return &failure{kind: kind, message: fmt.Sprintf(format, args...)}
}

// Lookup matches the app name case-insensitively and surfaces RPC errors.
// An absent app returns nil without an error.
func Lookup(ctx context.Context, conn *grpcclient.AgentConnection, appID string) (*agentpb.AppContainer, error) {
	if conn == nil || conn.ContainerService == nil {
		return nil, errors.New("container service unavailable")
	}
	stream, err := conn.ContainerService.ListContainers(ctx, &agentpb.ListContainersRequest{})
	if err != nil {
		return nil, err
	}
	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if c := resp.GetContainer(); c != nil && strings.EqualFold(c.GetAppName(), appID) {
			return c, nil
		}
	}
}

// CrashError reports c's recorded exit as an ErrAppCrashed error naming
// the exit code, the agent's termination reason, and where the logs are.
func CrashError(appID string, c *agentpb.AppContainer) error {
	what := "stopped unexpectedly"
	if c.GetRunningState() == agentpb.AppRunningState_CRASH_LOOPING {
		what = "is crash-looping"
	}
	detail := "no exit status was recorded"
	if reason := c.GetTerminationReason(); reason != "" {
		detail = fmt.Sprintf("exit code %d, termination reason %q", c.GetExitCode(), reason)
	}
	return failuref(ErrAppCrashed, "app %s %s (%s); see its logs with `wendy device logs --app %s`", appID, what, detail, appID)
}

// Verdict identifies who owns the current task after a state poll.
type Verdict int

const (
	// Own: the app is the run's own; it is judged by its records.
	Own Verdict = iota
	// Replaced: another deployment replaced the app.
	Replaced
	// ExitUnreported: the app shows a sign of a replacement that an agent
	// reporting no exits (reportsExits) also shows for an exit its restart
	// policy recovered from — the app running with no restart counted past
	// the baseline, or crash-looping with no exit recorded — and no record
	// the run saw showed that this agent reports exits. The run cannot tell
	// which (noteExitUnreported, UnreportedExitOutcome).
	ExitUnreported
)
