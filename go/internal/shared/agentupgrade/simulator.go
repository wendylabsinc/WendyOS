// Package agentupgrade resolves, validates, uploads and verifies Wendy agent releases.
package agentupgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// InstallSimulatorAgent installs the stable agent on a verified simulator.
// The caller owns the returned connection even if verification failed.
func InstallSimulatorAgent(ctx context.Context, repair managedvm.AgentRepair) (*grpcclient.AgentConnection, string, error) {
	return SimulatorInstaller{}.Install(ctx, repair)
}

// SimulatorInstaller lets the host provide release credentials or sign an
// upload. The zero value uses public releases with no detached signature.
type SimulatorInstaller struct {
	Resolve func(context.Context, string, string, bool) ([]byte, string, string, error)
	Upload  func(context.Context, agentpb.WendyAgentServiceClient, []byte, string) error
}

// Install checks ownership again immediately before upload and verifies both
// the running executable digest and the supervisor's verdict after restart.
func (i SimulatorInstaller) Install(ctx context.Context, repair managedvm.AgentRepair) (*grpcclient.AgentConnection, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if repair.Connection == nil || repair.Connection.AgentService == nil || repair.Connection.SimulatorName == "" ||
		repair.Info == nil || repair.CheckTarget == nil || repair.Reconnect == nil {
		return nil, "", errors.New("simulator repair requires a verified target and reconnect callback")
	}
	if i.Resolve == nil {
		i.Resolve = Resolver{}.ResolveArtifact
	}
	if i.Upload == nil {
		i.Upload = func(ctx context.Context, svc agentpb.WendyAgentServiceClient, data []byte, hash string) error {
			return Upload(ctx, svc, data, hash, nil)
		}
	}
	conn, info, reconnect := repair.Connection, repair.Info, repair.Reconnect
	name := conn.SimulatorName
	artifact, expectedVersion, _, err := i.Resolve(ctx, info.GetOs(), info.GetCpuArchitecture(), false)
	if err != nil {
		return nil, "", fmt.Errorf("resolving official simulator agent: %w", err)
	}
	if err := CheckLocalArtifact(artifact, info.GetOs(), info.GetCpuArchitecture()); err != nil {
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
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := i.Upload(ctx, conn.AgentService, artifact, expectedHash); err != nil && !errors.Is(err, ErrUnconfirmed) {
		return nil, "", fmt.Errorf("uploading simulator agent: %w", err)
	}
	_ = conn.Close()
	next, err := WaitForRestart(ctx, reconnect, RestartOptions{})
	if err != nil {
		return next, "", fmt.Errorf("reconnecting to updated simulator: %w", err)
	}
	if next == nil || next.AgentService == nil || next.SimulatorName != name {
		return next, "", fmt.Errorf("reconnecting to updated simulator: expected vm:%s", name)
	}
	verified, err := VerifyAfterUpdate(ctx, next.AgentService, expectedHash, expectedVersion, VerifyOptions{RequireHash: true})
	if err != nil {
		var mismatch *VerificationError
		if errors.As(err, &mismatch) {
			err = fmt.Errorf("%w — refresh this simulator's status and retry Finish setup", err)
		}
		return next, "", fmt.Errorf("verifying agent for vm:%s: %w", name, err)
	}
	if _, next, err = AwaitVerdict(ctx, next, reconnect, expectedHash, VerdictOptions{}); err != nil {
		return next, "", fmt.Errorf("verifying agent for vm:%s: %w", name, err)
	}
	return next, verified.Version, nil
}
