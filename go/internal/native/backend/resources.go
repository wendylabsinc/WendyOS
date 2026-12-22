package backend

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/containerops"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/telemetry"
)

func (b *Backend) Resources(session uint64) (*telemetry.Snapshot, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	sampleCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return b.top.Sample(sampleCtx, conn.ContainerService, conn.AgentService)
}
func (b *Backend) Ports(app string, session uint64) ([]*pb.PortEntry, error) {
	ctx, done := b.begin()
	defer done()
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return containerops.Ports(ctx, conn.ContainerService, app)
}

func (b *Backend) StartApp(app string, session uint64) error {
	ctx, conn, done, err := b.deviceRPC(session)
	if err != nil {
		return err
	}
	defer done()
	return containerops.Start(ctx, conn.ContainerService, app)
}
func (b *Backend) StopApp(app string, session uint64) error {
	ctx, conn, done, err := b.deviceRPC(session)
	if err != nil {
		return err
	}
	defer done()
	return containerops.Stop(ctx, conn.ContainerService, app)
}

// DeleteApp removes the deployment, retaining images and persistent volumes.
// A confirmation must remain bound to the device session where it was shown.
func (b *Backend) DeleteApp(app string, session uint64) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 || strings.TrimSpace(app) == "" {
		return errors.New("an app and device session are required")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	return containerops.Delete(ctx, conn.ContainerService, app, containerops.DeleteOptions{})
}
