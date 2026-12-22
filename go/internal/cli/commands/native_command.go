package commands

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func runNativeCommandWithAgent(ctx context.Context, conn *grpcclient.AgentConnection, cwd string, cfg *appconfig.AppConfig, opts runOptions, version *agentpb.GetAgentVersionResponse) error {
	if err := validateNativeCommandOptions(cfg, opts, version); err != nil {
		return err
	}
	// The agent uses platform to select its native runtime, including when the
	// manifest omitted it and the target supplied the default.
	cfg.Platform = appconfig.PlatformDarwin
	entries, err := projectinput.NativeCommandFiles(cwd, cfg)
	if err != nil {
		return err
	}
	manifest, _, err := buildCombinedManifest(entries)
	if err != nil {
		return err
	}
	if !path.IsAbs(cfg.Run.Command) {
		command := path.Clean(cfg.Run.Command)
		if !slices.ContainsFunc(manifest.Files, func(f *agentpb.FileSyncEntry) bool { return path.Clean(f.Path) == command && f.Mode&0111 != 0 }) {
			return fmt.Errorf("run.command %q must be an executable in the synced files (use chmod +x for a script)", cfg.Run.Command)
		}
	}
	req := &agentpb.CreateContainerRequest{
		AppName: cfg.AppID, Cmd: cfg.Run.Command, WorkingDir: cfg.Run.Cwd,
		UserArgs: cfg.Run.Args, Env: mergeEnvEntries(resolveServiceEnv(cfg), opts.env), RestartPolicy: resolveRestartPolicy(opts),
	}
	if len(opts.userArgs) > 0 {
		req.UserArgs = opts.userArgs
	}
	hash, err := watchDesiredHash(struct {
		Request *agentpb.CreateContainerRequest
		Config  *appconfig.AppConfig
		Files   *agentpb.FileSyncManifest
	}{req, cfg, manifest})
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
	if err := syncFiles(ctx, conn, cfg.AppID, entries); err != nil {
		return fmt.Errorf("syncing native app files: %w", err)
	}
	if err := runMacOSNativeContainer(ctx, conn, cfg, req, opts); err != nil {
		return err
	}
	opts.watchState.record(key, hash)
	return nil
}

func validateNativeCommandOptions(cfg *appconfig.AppConfig, opts runOptions, version *agentpb.GetAgentVersionResponse) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if version.GetOs() != "darwin" {
		return fmt.Errorf("run.command requires a native Darwin agent target")
	}
	if !slices.Contains(version.GetFeatureset(), "native-process") {
		return fmt.Errorf("this Mac agent does not support run.command; update Wendy Agent on the target Mac to a version advertising native-process, then run again")
	}
	if opts.buildType != "" || opts.dockerfile != "" || opts.builder != "" || opts.buildHost != "" || opts.product != "" || opts.debug || opts.gpuArch != "" {
		return fmt.Errorf("run.command cannot be combined with build selections (--build-type, --dockerfile, --builder, --build-host, --product, --debug, or --gpu-arch)")
	}
	return nil
}
