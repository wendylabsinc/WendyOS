package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
)

var simulatorUpdateConnect = connectSimulatorAgent
var simulatorUpdateResolve = resolveAgentArtifact
var simulatorUpdateUpload = deviceUpdateUpload

// Use the product updater's artifact channel, validation and supervisor
// verdict. The shared simulator service controls target and capability checks.
func installSimulatorAgent(ctx context.Context, repair managedvm.AgentRepair) (*grpcclient.AgentConnection, string, error) {
	conn, info, reconnect := repair.Connection, repair.Info, repair.Reconnect
	name := conn.SimulatorName
	artifact, expectedVersion, _, err := simulatorUpdateResolve(ctx, info.GetOs(), info.GetCpuArchitecture(), false)
	if err != nil {
		return nil, "", fmt.Errorf("resolving official simulator agent: %w", err)
	}
	if err := checkLocalAgentArtifact(artifact, info.GetOs(), info.GetCpuArchitecture()); err != nil {
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	digest := sha256.Sum256(artifact)
	expectedHash := hex.EncodeToString(digest[:])
	if err := repair.CheckTarget(); err != nil {
		return nil, "", err
	}
	if err := simulatorUpdateUpload(ctx, conn.AgentService, artifact, expectedHash); err != nil && !errors.Is(err, errAgentUpdateUnconfirmed) {
		return nil, "", fmt.Errorf("uploading simulator agent: %w", err)
	}
	_ = conn.Close()
	next, err := waitForUpdatedAgentReady(ctx, reconnect, agentRestartWaitOptions{})
	if err != nil {
		return next, "", fmt.Errorf("reconnecting to updated simulator: %w", err)
	}
	verified, err := verifyAgentAfterUpdate(ctx, next.AgentService, expectedHash, expectedVersion, agentVerifyWaitOptions{RequireHash: true})
	if err != nil {
		// The shared CLI verifier suggests an untargeted device update. Keep
		// recovery scoped to this simulator, even when a physical default exists.
		detail := strings.ReplaceAll(err.Error(), "re-run 'wendy device update'", "refresh this simulator's status and retry Finish setup")
		return next, "", fmt.Errorf("verifying agent for vm:%s: %s", name, detail)
	}
	if _, next, err = awaitAgentVerdict(ctx, next, reconnect, expectedHash, func() {}); err != nil {
		return next, "", fmt.Errorf("verifying agent for vm:%s: %w", name, err)
	}
	return next, verified.Version, nil
}
