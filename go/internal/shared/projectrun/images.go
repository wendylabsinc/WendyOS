package projectrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectactivate"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectports"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"
	"github.com/wendylabsinc/wendy/go/internal/shared/remotehost"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func (op *operation) prepareImage(ctx context.Context) error {
	switch op.Type {
	case "docker", "swift":
		if op.file == "" {
			gpu := imagebuild.ResolveGPUArch(ctx, op.Dir, "", op.target)
			flags := imagebuild.DebugStagefileOptions(op.req.Debug)
			flags = append(flags, imagebuild.Ros2StagefileOptions(op.Config.ResolveROS2ConfigForService(op.req.Service))...)
			file, err := op.builder.ResolveDockerfile(op.Dir, "", false, gpu, flags...)
			if err != nil {
				return err
			}
			op.file = file
		}
	case "python":
		if _, err := os.Stat(filepath.Join(op.Dir, "Dockerfile")); errors.Is(err, os.ErrNotExist) {
			if _, err := imagebuild.GeneratePythonDockerfile(op.Dir, op.req.Debug); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		op.file = "Dockerfile"
	default:
		return fmt.Errorf("unsupported project type %q", op.Type)
	}
	op.args = map[string]string{
		"WENDY_PLATFORM": projectservices.WendyPlatform(op.version.GetDeviceType()),
		"WENDY_DEBUG":    fmt.Sprintf("%t", op.req.Debug),
	}
	op.builder.ApplyDeviceBuildArgHints(op.args, op.version)
	return ctx.Err()
}

func (op *operation) remoteOptions(platform string, args map[string]string) remotehost.Options {
	return remotehost.Options{
		Host: op.BuildHost, TargetName: op.target.Addr, AppID: op.Config.AppID,
		Platform: platform, Args: args, Dockerfile: op.file, Connect: op.Connect,
		Prepare: func(ctx context.Context, dir, file string) (string, error) {
			return op.builder.PrepareDockerBuildFile(dir, file, imagebuild.ResolveGPUArch(ctx, dir, "", op.target))
		},
	}
}

func (op *operation) services(ctx context.Context) (*deploy.Receipt, error) {
	b := op.builder
	opts := projectservices.Options{
		RequireRegistryAuth: b.RequireRegistryAuth, RegistryPort: remotehost.RegistryPort,
		PrepareVMAppPorts: projectports.Policy{}.PrepareVMAppPorts, AfterStart: projectready.AfterStart,
		ResolveGPUArchForDirs: imagebuild.ResolveGPUArchForDirs,
		DebugStagefileOptions: imagebuild.DebugStagefileOptions, FrameworkStagefileOptions: imagebuild.FrameworkStagefileOptions,
		ApplyDeviceBuildArgHints: b.ApplyDeviceBuildArgHints, ResolveDockerfile: b.ResolveDockerfile,
		PrepareDockerBuildFile: b.PrepareDockerBuildFile, BuildAndPushImageForAgent: b.BuildAndPushImageForAgent,
		BeforeBuild: func(ctx context.Context, v *agentpb.GetAgentVersionResponse) (context.Context, error) {
			if op.BuildHost != "" {
				return ctx, buildpreflight.CheckDeviceSpace(v)
			}
			return ctx, buildpreflight.Prepare(ctx, "", v, false)
		},
	}
	if op.BuildHost != "" {
		opts.OpenRemote = func(ctx context.Context, target *grpcclient.AgentConnection, platform string, args map[string]string) (projectservices.Remote, error) {
			return remotehost.OpenServices(ctx, target, op.remoteOptions(platform, args))
		}
	}
	return projectservices.Run(ctx, op.target, op.Config, op.req, opts)
}

func (op *operation) create(ctx context.Context, image string, userArgs []string) (*deploy.Receipt, error) {
	raw, err := json.Marshal(op.Config)
	if err != nil {
		return nil, err
	}
	return projectactivate.Create(ctx, op.target, op.Config, op.req, &agentpb.CreateContainerRequest{
		ImageName: image, AppName: op.Config.AppID, AppConfig: raw, RestartPolicy: op.restart, UserArgs: userArgs, Env: op.environment,
	})
}

func (op *operation) swift(ctx context.Context, arch string) (*deploy.Receipt, error) {
	if err := op.builder.RequireRegistryAuth(ctx, op.target); err != nil {
		return nil, err
	}
	if err := buildpreflight.CheckToolchain(ctx, op.Dir, op.version); err != nil {
		return nil, err
	}
	out := op.req.Progress
	if err := swifttoolchain.EnsureSwiftVersion(ctx, out, out); err != nil {
		return nil, err
	}
	product, err := swifttoolchain.FindProduct(ctx, op.Dir, op.req.Product, false)
	if err != nil {
		return nil, err
	}
	port := remotehost.RegistryPort(op.version.GetOs())
	addr, mtls, cleanup, _, err := op.builder.ResolveRegistryForSwiftAgent(ctx, op.target, port)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := imagebuild.BuildSwiftContainerImage(ctx, op.Dir, product, addr, arch, mtls, op.req.Debug, out, out); err != nil {
		return nil, err
	}
	var args []string
	if op.Config.Run != nil {
		args = op.Config.Run.Args
	}
	return op.create(ctx, fmt.Sprintf("localhost:%d/%s:latest", port, strings.ToLower(product)), args)
}
