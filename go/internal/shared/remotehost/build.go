// Package remotehost builds project images on a selected Wendy agent and
// verifies delivery to the authenticated devices that will run them.
package remotehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/remotebuild"
)

// Connect opens a dedicated agent connection for a named device. The caller
// transfers ownership of this connection, including the operator credential
// selected at authentication, to the build for its duration.
type Connect func(context.Context, string) (*grpcclient.AgentConnection, error)

// Options describes a remote builder and the image to deliver. Connect must
// resolve Host independently of the target. TargetName is only a display label.
// A headless caller can leave the presentation callbacks unset.
type Options struct {
	Host, AppID, Platform, Dockerfile, Chunking, TargetName string
	Args                                                    map[string]string
	Connect                                                 Connect

	// Prepare resolves the requested build file in the local project directory.
	// Compile Stagefiles here using the target's GPU architecture. When unset,
	// Dockerfile must already be a resolved path relative to the project.
	Prepare func(ctx context.Context, dir, requested string) (string, error)
	// Confirm is the only way to enable a disabled host. Nil leaves it unchanged.
	Confirm     func(string) (bool, error)
	Notify      func(string)
	DisplayName func(string, *grpcclient.AgentConnection) string
	// Present runs work once, synchronously, with a writer for the build stream.
	// The default runs it with deploy.Request.Progress.
	Present func(ctx context.Context, host string, work func(context.Context, io.Writer) error) error
	// Classify can tag remote failures for clients with local fallback policies.
	Classify func(host string, err error) error
}

// Fleet supplies optional additional targets for one image. Check must verify
// that each connected member can run the requested platform before building.
// Deploy runs once per confirmed delivery, while that connection is still open.
type Fleet struct {
	Names   []string
	Connect Connect
	Check   func(context.Context, string, *grpcclient.AgentConnection) error
	Deploy  func(context.Context, *grpcclient.AgentConnection, string) error
}

// Outcome records one member's delivery and optional deployment. Err reports
// either a missing delivery or a failed deployment on that member.
type Outcome struct {
	Name, AssetID, Image string
	Err                  error
}

// Build delivers one image and returns its target-local registry reference
// only after the host confirms delivery. The caller retains the target and
// decides whether to create, start or wait for the application.
func Build(ctx context.Context, target *grpcclient.AgentConnection, request deploy.Request, opts Options) (string, error) {
	outcomes, err := BuildFleet(ctx, target, request, opts, Fleet{})
	if err != nil {
		return "", err
	}
	return outcomes[0].Image, nil
}

type builder struct {
	opts Options
	conn *grpcclient.AgentConnection
	caps *agentpbv2.GetBuildCapabilitiesResponse
}

func open(ctx context.Context, opts Options) (*builder, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.Host) == "" || opts.Connect == nil {
		return nil, errors.New("remote build requires a build host and connector")
	}
	if opts.Platform == "" {
		return nil, errors.New("remote build requires a target platform")
	}
	conn, err := opts.Connect(ctx, opts.Host)
	if err != nil {
		return nil, fmt.Errorf("connecting to build host %s: %w", opts.Host, err)
	}
	if conn == nil || conn.BuildService == nil {
		conn.Close()
		return nil, fmt.Errorf("%s is not a WendyOS device with a build service", opts.Host)
	}
	if opts.DisplayName != nil {
		opts.Host = opts.DisplayName(opts.Host, conn)
	}
	caps, err := remotebuild.Prepare(ctx, conn.BuildService, opts.Host, opts.Platform, opts.Confirm, opts.Notify)
	if err == nil {
		err = CheckChunking(opts.Host, caps, opts.Chunking)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	if conn.ContainerService == nil || conn.Conn == nil {
		conn.Close()
		return nil, fmt.Errorf("build host %s has no context transfer connection", opts.Host)
	}
	return &builder{opts: opts, conn: conn, caps: caps}, nil
}

func (b *builder) failure(err error) error {
	if b.opts.Classify != nil {
		return b.opts.Classify(b.opts.Host, err)
	}
	return fmt.Errorf("build on %s failed or did not complete: %w", b.opts.Host, err)
}

func pack(ctx context.Context, dir, file string) ([]byte, error) {
	if dir == "" || file == "" || !filepath.IsLocal(file) {
		return nil, fmt.Errorf("remote build requires a project directory and a relative build file, got %q", file)
	}
	return remotebuild.Pack(ctx, dir, filepath.Join(dir, file))
}

// submit binds authorization to the exact manifest that was transferred.
// Each invocation owns its spec, including mutable per-target grants.
func (b *builder) submit(ctx context.Context, content []byte, spec *agentpbv2.BuildSpec, grants *authorization, stream io.Writer) (*agentpbv2.BuildImageResult, error) {
	manifest, err := remotebuild.Push(ctx, b.conn.ContainerService, content)
	if err != nil {
		return nil, err
	}
	spec.Context = manifest
	if err := grants.bind(ctx, spec); err != nil {
		return nil, err
	}
	return remotebuild.Image(ctx, b.conn.BuildService, spec, stream)
}

// BuildFleet shares a single build among the primary device and any additional
// members. A single-target error is returned directly. For multiple devices,
// inspect every Outcome.Err even when the overall build returned nil.
func BuildFleet(ctx context.Context, target *grpcclient.AgentConnection, request deploy.Request, opts Options, fleet Fleet) ([]Outcome, error) {
	if target == nil || opts.AppID == "" || request.ProjectPath == "" {
		return nil, errors.New("remote build requires a target, app ID and project directory")
	}
	if len(fleet.Names) > 0 && (fleet.Connect == nil || fleet.Check == nil) {
		return nil, errors.New("fleet builds require a connector and a target compatibility check")
	}
	b, err := open(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer b.conn.Close()
	host := b.opts.Host
	if err := CheckFleet(host, b.caps, 1+len(fleet.Names)); err != nil {
		return nil, err
	}

	file := opts.Dockerfile
	if opts.Prepare != nil {
		file, err = opts.Prepare(ctx, request.ProjectPath, file)
		if err != nil {
			return nil, err
		}
	}
	content, err := pack(ctx, request.ProjectPath, file)
	if err != nil {
		return nil, err
	}

	// Identify each destination once. The image used by the runtime must name
	// the same device-local registry and repository the builder delivered to.
	connections := []*grpcclient.AgentConnection{target}
	targets := make([]*agentpbv2.PushTarget, 0, 1+len(fleet.Names))
	destinations := make(map[string]*grpcclient.AgentConnection, 1+len(fleet.Names))
	var outcomes []Outcome
	for i, name := range append([]string{opts.TargetName}, fleet.Names...) {
		conn := target
		if i > 0 {
			conn, err = fleet.Connect(ctx, name)
			if err != nil {
				return nil, fmt.Errorf("connecting to %s: %w", name, err)
			}
			if conn == nil {
				return nil, fmt.Errorf("no connection for fleet target %s", name)
			}
			defer conn.Close()
			if err := fleet.Check(ctx, name, conn); err != nil {
				return nil, err
			}
			connections = append(connections, conn)
		}
		base, err := TargetBase(ctx, conn)
		if err != nil {
			if i == 0 {
				return nil, err
			}
			return nil, fmt.Errorf("resolving %s as a delivery target: %w", name, err)
		}
		id := base.GetAssetUuid()
		if destinations[id] != nil {
			return nil, fmt.Errorf("duplicate delivery target %s", id)
		}
		base.Repository = Repository(opts.AppID)
		targets = append(targets, base)
		destinations[id] = conn
		outcomes = append(outcomes, Outcome{Name: name, AssetID: id, Image: fmt.Sprintf("localhost:%d/%s", base.GetRegistryPort(), base.GetRepository())})
	}
	grants, err := negotiate(ctx, b.conn, b.caps, targets, destinations)
	if err != nil {
		return nil, b.failure(err)
	}
	spec := imageSpec(opts.AppID, opts.Platform, file, opts.Args, opts.Chunking, nil, targets)
	var result *agentpbv2.BuildImageResult
	work := func(ctx context.Context, out io.Writer) error {
		var err error
		result, err = b.submit(ctx, content, spec, grants, out)
		return err
	}
	if opts.Present != nil {
		err = opts.Present(ctx, host, work)
	} else {
		err = work(ctx, request.Progress)
	}
	if err != nil {
		return nil, b.failure(err)
	}

	for i := range outcomes {
		outcome := &outcomes[i]
		outcome.Err = remotebuild.CheckDelivery(result, outcome.AssetID)
		if outcome.Err != nil && len(outcomes) == 1 {
			label := outcome.Name
			if label == "" {
				label = "the device"
			}
			return nil, fmt.Errorf("image built on %s but could not be delivered to %s: %w", host, label, outcome.Err)
		}
		if outcome.Err == nil && fleet.Deploy != nil {
			outcome.Err = fleet.Deploy(ctx, connections[i], outcome.Image)
			if outcome.Err != nil && len(outcomes) == 1 {
				return nil, outcome.Err
			}
		}
	}
	return outcomes, nil
}
