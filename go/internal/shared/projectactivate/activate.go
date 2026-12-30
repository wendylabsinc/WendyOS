// Package projectactivate creates and starts a single Wendy application on
// an existing agent connection. The caller owns the connection, image transfer
// and deployment fingerprint. Detached starts never run host-side hooks.
package projectactivate

import (
	"context"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func validate(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if conn == nil || conn.UnverifiedPlaintext() {
		return errors.New("run requires an authenticated device session")
	}
	if conn.ContainerService == nil {
		return errors.New("deployment connection has no container service")
	}
	if cfg == nil || cfg.AppID == "" || cfg.ServiceName != "" || len(cfg.Services) > 0 {
		return errors.New("deployment requires a single application configuration")
	}
	return nil
}

// Create installs a previously transferred native app or registry image.
// The supplied request already contains the effective environment and policy.
// With Start disabled the agent creates the container without starting it.
func Create(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, req deploy.Request, createReq *agentpb.CreateContainerRequest) (*deploy.Receipt, error) {
	if err := validate(ctx, conn, cfg); err != nil {
		return nil, err
	}
	if createReq.GetAppName() != cfg.ContainerName() {
		return nil, errors.New("container request belongs to another application")
	}
	if !req.Start && req.WaitReady {
		return nil, errors.New("readiness requires starting the application")
	}
	if _, err := deploy.Create(ctx, conn.ContainerService, createReq, deploy.Creation{}); err != nil {
		return nil, fmt.Errorf("creating container: %w", err)
	}
	if !req.Start {
		return &deploy.Receipt{Status: "created", App: cfg.AppID, Readiness: projectready.NotChecked}, nil
	}
	return startDetached(ctx, conn, cfg, req, nil)
}

// TryReuse handles an unchanged application when the device still has its
// image. A miss allows normal delivery. Once verified, a lifecycle failure is
// final and returns handled=true to prevent a redundant build or replacement.
func TryReuse(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, req deploy.Request, deviceKey, inputHash string) (receipt *deploy.Receipt, handled bool, err error) {
	if err := validate(ctx, conn, cfg); err != nil {
		return nil, false, err
	}
	if !req.Start {
		return nil, false, nil
	}
	observed := VerifiedContainer(ctx, conn, cfg, deviceKey, inputHash)
	if observed == nil {
		return nil, false, ctx.Err()
	}
	if observed.GetRunningState() == agentpb.AppRunningState_RUNNING {
		receipt, err = afterStart(ctx, conn, cfg, req, observed)
	} else {
		receipt, err = startDetached(ctx, conn, cfg, req, projectenv.RestartPolicy(cfg))
	}
	return receipt, true, err
}

// Start waits for the agent's explicit Started acknowledgement. A nil policy
// preserves the one supplied at creation. The caller must cancel ctx to release
// the stream when finished with its output.
func Start(ctx context.Context, service agentpb.WendyContainerServiceClient, cfg *appconfig.AppConfig, policy *agentpb.RestartPolicy) (deploy.StartStream, error) {
	if service == nil || cfg == nil || cfg.AppID == "" {
		return nil, errors.New("a container service and application name are required")
	}
	ctx = projectservices.WithAgentHook(ctx, cfg)
	if policy == nil {
		return deploy.Start(ctx, service, cfg.ContainerName())
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := service.StartContainer(ctx, &agentpb.StartContainerRequest{AppName: cfg.ContainerName(), RestartPolicy: policy})
	if err != nil {
		return nil, err
	}
	if err := deploy.AwaitStarted(stream); err != nil {
		return nil, fmt.Errorf("waiting for existing container start: %w", err)
	}
	return stream, nil
}

func startDetached(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, req deploy.Request, policy *agentpb.RestartPolicy) (*deploy.Receipt, error) {
	rpc, cancel := context.WithCancel(ctx)
	stream, err := Start(rpc, conn.ContainerService, cfg, policy)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("starting container: %w", err)
	}
	if req.WaitReady {
		// Read through startup so noisy applications cannot stall before
		// opening their readiness port. Stop and join this worker on all exits.
		done := make(chan struct{})
		go func() {
			defer close(done)
			deploy.Drain(stream)
		}()
		defer func() {
			cancel()
			<-done
		}()
	} else {
		// The task outlives its output RPC once the agent acknowledges it.
		cancel()
	}
	return afterStart(ctx, conn, cfg, req, nil)
}

func afterStart(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, req deploy.Request, observed *agentpb.AppContainer) (*deploy.Receipt, error) {
	receipt, err := projectready.AfterStart(ctx, conn, req, cfg.AppID, observed, cfg)
	if receipt.Status == "" {
		return nil, err
	}
	return &receipt, err
}
