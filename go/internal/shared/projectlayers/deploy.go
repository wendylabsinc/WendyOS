package projectlayers

import (
	"context"
	"errors"
	"sync"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Prepared binds ordered layer headers and signed image configuration to the
// channel that completed the upload. Use Run once and Close after streaming.
type Prepared struct {
	connection        *grpcclient.AgentConnection
	request           *agentpb.RunContainerLayersRequest
	hook              string
	owned             bool
	mu                sync.Mutex
	submitted, closed bool
}

// Connection returns the current channel for log subscriptions and readiness
// checks. The caller borrows it until Close, including after a resumed upload.
func (p *Prepared) Connection() *grpcclient.AgentConnection { return p.connection }

// Close releases a replacement channel and leaves the original one open.
func (p *Prepared) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	if p.owned {
		return p.connection.Close()
	}
	return nil
}

// Run submits the prepared request, attaching the configured device-side
// hook. The caller must cancel ctx when it stops consuming the stream.
// A transport error may occur after submission, so a second call is refused.
func (p *Prepared) Run(ctx context.Context, releaseID *string) (grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.closed || p.submitted || p.request == nil {
		p.mu.Unlock()
		return nil, errors.New("prepared run is no longer available")
	}
	p.submitted = true
	p.request.ReleaseId = releaseID
	p.mu.Unlock()
	if p.hook != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, appconfig.PostStartAgentHookMetadataKey, p.hook)
	}
	return p.connection.ContainerService.RunContainer(ctx, p.request)
}

// Deploy builds, uploads and starts a single app in detached mode. It never
// closes conn or retries RunContainer. Started records the explicit agent
// acknowledgement even if readiness subsequently fails.
func Deploy(ctx context.Context, conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, req deploy.Request, opts Options) (Result, error) {
	prepared, result, err := Prepare(ctx, conn, appCfg, req, opts)
	if err != nil {
		return result, err
	}
	defer prepared.Close()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	result.RunRequested = true
	var releaseID *string
	if opts.ReleaseID != "" {
		releaseID = &opts.ReleaseID
	}
	stream, err := prepared.Run(runCtx, releaseID)
	if err != nil {
		return result, err
	}
	if stream == nil {
		return result, errors.New("agent returned no application start stream")
	}
	if err := deploy.AwaitStarted(stream); err != nil {
		return result, err
	}
	result.Started = true
	// Keep application output flowing while readiness probes wait for the app.
	go deploy.Drain(stream)
	result.Receipt, err = projectready.AfterStart(ctx, prepared.Connection(), req, appCfg.AppID, nil, appCfg)
	return result, err
}
