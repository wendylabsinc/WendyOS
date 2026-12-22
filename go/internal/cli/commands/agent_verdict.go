package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// AgentVerdictPrefix distinguishes supervisor verdicts from network diagnostics.
const AgentVerdictPrefix = agentupgrade.AgentVerdictPrefix

var verdictOptions agentupgrade.VerdictOptions

func awaitAgentVerdict(ctx context.Context, conn *grpcclient.AgentConnection, reconnect func(context.Context) (*grpcclient.AgentConnection, error), uploadedSHA string, waiting func()) (agentupgrade.Verdict, *grpcclient.AgentConnection, error) {
	opts := verdictOptions
	opts.Waiting = waiting
	return agentupgrade.AwaitVerdict(ctx, conn, reconnect, uploadedSHA, opts)
}

// printRejectedJSON gives --json callers (and the MCP tool) a rejection, at a
// trial or at the check before it; running is the agent the device runs now.
func printRejectedJSON(err error, running string) {
	var rejected *agentupgrade.RejectedError
	var refused *agentupgrade.CheckRefusedError
	if !errors.As(err, &rejected) && !errors.As(err, &refused) {
		return
	}
	msg := err.Error()
	if refused != nil {
		msg += "; the device kept agent " + running
	}
	b, _ := json.Marshal(map[string]string{"status": "rejected", "message": msg, "version": running})
	fmt.Println(string(b))
}

// cloudBinaryHint tells the user what becomes of a --binary agent once an OS
// update the CLI does not wait for reboots the device.
func cloudBinaryHint(binaryPath string, supervised bool) string {
	if supervised {
		return fmt.Sprintf("The OS update is rebooting the device. The agent supervisor keeps your --binary agent only "+
			"if it is newer than the new image's agent, and checks it again on the new OS. Once the device is back online, "+
			"check with 'wendy device info', and re-run 'wendy device update --binary %s' if it runs another agent.", binaryPath)
	}
	return fmt.Sprintf("The OS update is rebooting the device; its new image ships a bundled agent. "+
		"Re-run 'wendy device update --binary %s' once it is back online to restore your dev agent.", binaryPath)
}

func announceAgentCheck(w io.Writer) func() {
	return func() {
		fmt.Fprintln(w, "Checking the new agent on the device (usually about 15 seconds)...")
	}
}

// confirmAgentAfterRestart waits for the verdict on a routine update and keeps
// going with whichever agent the device ends up on. With a supervisor, a
// failed first reconnect is not final: a trial that never listens is replaced
// only at its deadline, so the verdict wait keeps dialling.
func confirmAgentAfterRestart(ctx context.Context, supervised bool, reconnect func(context.Context) (*grpcclient.AgentConnection, error), sha string, w io.Writer) (*grpcclient.AgentConnection, error) {
	conn, err := reconnect(ctx)
	if err != nil {
		if !supervised {
			return nil, fmt.Errorf("agent did not come back after update: %w", err)
		}
		conn = nil
	}
	_, conn, err = awaitAgentVerdict(ctx, conn, reconnect, sha, announceAgentCheck(w))
	if err != nil {
		if conn == nil {
			return nil, fmt.Errorf("agent did not come back after update: %w", err)
		}
		fmt.Fprintf(w, "%v\nContinuing with the agent the device runs now.\n", err)
	}
	return conn, nil
}

// keptAcrossOSUpdate reports whether the supervisor kept the --binary agent
// over an OS update, as it does for a dev build or one newer than the new
// image's agent. Otherwise the agent is uploaded again, which starts a trial.
func keptAcrossOSUpdate(resp *agentpb.GetAgentVersionResponse, sha string) (message string, ok bool) {
	if resp.GetSupervision() == nil || resp.GetBinarySha256() != sha {
		return "", false
	}
	return fmt.Sprintf("Your --binary agent (version %s) was kept across the OS update.", resp.GetVersion()), true
}
