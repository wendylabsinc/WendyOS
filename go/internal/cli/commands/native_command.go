package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/cli/swifttoolchain"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/nativebuild"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// nativeBuilder keeps all prompting and terminal presentation in the CLI.
func nativeBuilder(ctx context.Context, opts runOptions) nativebuild.Builder {
	return nativebuild.Builder{
		Reporter:  nativeReporter(ctx),
		Xcode:     cliXcode(ctx),
		Stderr:    os.Stderr,
		Preflight: checkToolchainBuildPrerequisites,
		SwiftProduct: func(_ context.Context, cwd, product string) (string, error) {
			name, err := swifttoolchain.FindSwiftProductWithActiveSwiftOptions(cwd, product, !opts.yes && isInteractiveTerminal())
			if errors.Is(err, swifttoolchain.ErrUserCancelled) {
				return "", ErrUserCancelled
			}
			return name, classifyCommandError(errConfigInvalid, err)
		},
	}
}

func nativeBuildError(err error) error {
	switch {
	case errors.Is(err, nativebuild.ErrTargetMismatch):
		return classifyCommandError(errProjectTargetMismatch, err)
	case errors.Is(err, nativebuild.ErrXcodeUnavailable):
		return classifyCommandError(errBuilderUnavailable, err)
	case errors.Is(err, ErrUserCancelled), errors.Is(err, errConfigInvalid), errors.Is(err, errDiskSpaceLow), errors.Is(err, context.Canceled):
		return err
	default:
		return classifyCommandError(errBuildFailed, err)
	}
}

func runNativeBuild(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, cfg *appconfig.AppConfig, opts runOptions, kind string) error {
	version, err := agentVersionForRun(ctx, conn)
	if err != nil {
		return fmt.Errorf("querying device version: %w", err)
	}
	plan, err := nativeBuilder(ctx, opts).Plan(ctx, cfg, deploy.Request{ProjectPath: cwd, Product: opts.product, Debug: opts.debug, Progress: runProgressWriter(ctx)}, kind, version)
	if err != nil {
		return nativeBuildError(err)
	}
	if err := plan.Sync(ctx, conn); err != nil {
		return classifyCommandError(errTransferFailed, err)
	}
	return runMacOSNativeContainer(ctx, conn, cfg, plan.Create, opts)
}

func runNativeCommandWithAgent(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, cfg *appconfig.AppConfig, opts runOptions, version *agentpb.GetAgentVersionResponse) error {
	if err := validateNativeCommandOptions(cfg, opts, version); err != nil {
		return err
	}
	plan, err := nativeBuilder(ctx, opts).Plan(ctx, cfg, deploy.Request{ProjectPath: cwd}, "native-process", version)
	if err != nil {
		return err
	}
	req := plan.Create
	req.Env = mergeEnvEntries(req.Env, opts.env)
	req.RestartPolicy = resolveRestartPolicy(opts.withConfiguredRestartPolicy(cfg.RestartPolicy))
	if len(opts.userArgs) > 0 {
		req.UserArgs = opts.userArgs
	}
	hash, err := watchDesiredHash(struct {
		Request *agentpb.CreateContainerRequest
		Config  *appconfig.AppConfig
		Files   *agentpb.FileSyncManifest
	}{req, cfg, plan.Manifest})
	if err != nil {
		return err
	}
	key := watchServiceKey(deviceFingerprintKey(version), cfg.AppID, "")
	if opts.isWatch() && opts.watchState.matches(key, hash) && deviceContainerStates(ctx, conn)[strings.ToLower(cfg.ContainerName())] == agentpb.AppRunningState_RUNNING {
		cliLogln("Application %s is unchanged and running.", containerDisplayName(cfg))
		if !opts.detach && !opts.deploy {
			opts.watchState.reapCommand(runPostStartIfReady(ctx, opts.watchState.hookContext(ctx), conn, cfg, opts))
		}
		return nil
	}
	if err := plan.Sync(ctx, conn); err != nil {
		return err
	}
	if err := runMacOSNativeContainer(ctx, conn, cfg, req, opts); err != nil {
		return err
	}
	opts.watchState.record(key, hash)
	return nil
}

func validateNativeCommandOptions(cfg *appconfig.AppConfig, opts runOptions, version *agentpb.GetAgentVersionResponse) error {
	if err := nativebuild.ValidateCommand(cfg, version); err != nil {
		return err
	}
	if opts.buildType != "" || opts.dockerfile != "" || opts.builder != "" || opts.buildHost != "" || opts.product != "" || opts.debug || opts.gpuArch != "" {
		return fmt.Errorf("run.command cannot be combined with build selections (--build-type, --dockerfile, --builder, --build-host, --product, --debug, or --gpu-arch)")
	}
	return nil
}
