package remotehost

import (
	"context"
	"fmt"
	"io"

	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/remotebuild"
)

// Services shares one build host and one verified destination across service
// builds. The caller retains the target connection and schedules the services.
type Services struct {
	builder *builder
	base    *agentpbv2.PushTarget
	grants  *authorization
}

// OpenServices negotiates capabilities once for the group. Close the returned
// session after all Build calls finish.
func OpenServices(ctx context.Context, target *grpcclient.AgentConnection, opts Options) (*Services, error) {
	b, err := open(ctx, opts)
	if err != nil {
		return nil, err
	}
	base, err := TargetBase(ctx, target)
	if err != nil {
		b.conn.Close()
		return nil, err
	}
	grants, err := negotiate(ctx, b.conn, b.caps, []*agentpbv2.PushTarget{base}, map[string]*grpcclient.AgentConnection{base.GetAssetUuid(): target})
	if err != nil {
		b.conn.Close()
		return nil, err
	}
	return &Services{builder: b, base: base, grants: grants}, nil
}

// Close releases the build host, leaving the deployment target connected.
func (s *Services) Close() error { return s.builder.conn.Close() }

// Build transfers one prepared service context and confirms delivery of
// repo:latest. Independent services can build concurrently. Resolve build
// files locally before calling Build so lockfiles stay in the source tree.
func (s *Services) Build(ctx context.Context, dir, repo, dockerfile string, buildOut, logOut io.Writer) error {
	content, err := pack(ctx, dir, dockerfile)
	if err != nil {
		return err
	}
	opts := s.builder.opts
	spec := ServiceSpec(s.base, repo, opts.Platform, dockerfile, opts.Args, opts.Chunking, nil)
	id := s.base.GetAssetUuid()
	result, err := s.builder.submit(ctx, content, spec, s.grants, buildOut)
	if err != nil {
		return s.builder.failure(err)
	}
	if err := remotebuild.CheckDelivery(result, id); err != nil {
		if logOut != nil {
			fmt.Fprintf(logOut, "delivery to the device failed: %v\n", err)
		}
		return fmt.Errorf("image built on %s but could not be delivered to the device: %w", opts.Host, err)
	}
	return nil
}
