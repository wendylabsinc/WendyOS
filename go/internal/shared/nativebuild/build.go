// Package nativebuild prepares Darwin applications for an authenticated agent.
// It leaves device selection, prompts, container creation and startup to the host.
package nativebuild

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectenv"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Prepare builds a trusted project and syncs it to conn. The returned creation
// request carries the resolved configuration, arguments, environment and restart
// policy. The caller controls creation, startup and readiness. The input
// configuration is left unchanged, including implicit Brewfile and platform values.
func Prepare(ctx context.Context, conn *grpcclient.AgentConnection, cfg *appconfig.AppConfig, req deploy.Request) (*agentpb.CreateContainerRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg == nil || conn == nil || req.ProjectPath == "" {
		return nil, errors.New("native deployment requires a project directory, configuration and agent connection")
	}
	if conn.UnverifiedPlaintext() {
		return nil, errors.New("native deployment requires an authenticated device session")
	}
	app := *cfg
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if req.Service != "" || len(cfg.Services) != 0 {
		return nil, errors.New("native deployment requires a single application")
	}
	kind, err := projectinput.ResolveBuildType(req.ProjectPath, req.BuildType, cfg)
	if err != nil {
		return nil, err
	}
	if kind != "native-process" && kind != "swift" && kind != "xcode" {
		return nil, fmt.Errorf("project type %q does not support native Darwin deployment", kind)
	}
	if kind != "native-process" && runtime.GOOS != "darwin" {
		return nil, fmt.Errorf("%w: building %s for macOS requires a Darwin host", ErrTargetMismatch, kind)
	}
	if _, cached := conn.CachedAgentVersion(); !cached && conn.AgentService == nil {
		return nil, errors.New("target has no agent service")
	}
	version, err := projectcheck.AgentVersion(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("querying device version: %w", err)
	}
	if err := projectcheck.Entitlements(version, cfg); err != nil {
		return nil, err
	}
	if _, err := projectcheck.NetworkModes(version, conn.Addr, cfg); err != nil {
		return nil, err
	}
	var b Builder
	if req.Progress != nil {
		b.Reporter.Logf = func(format string, args ...any) { fmt.Fprintf(req.Progress, format+"\n", args...) }
		b.Xcode.BuildLog = func(name string) { b.Reporter.log("Xcode build log: %s", name) }
	}
	plan, err := b.Plan(ctx, &app, req, kind, version)
	if err != nil {
		return nil, err
	}
	if err := plan.Sync(ctx, conn); err != nil {
		return nil, err
	}
	return plan.Create, nil
}

// Builder supplies optional host-specific diagnostics and input selection.
// Its zero value uses noninteractive checks, product discovery and build tools.
type Builder struct {
	Reporter     Reporter
	Xcode        Xcode
	Stderr       io.Writer
	Preflight    func(context.Context, string, *agentpb.GetAgentVersionResponse) error
	SwiftProduct func(context.Context, string, string) (string, error)
}

// Plan binds an unsent creation request to the exact hashed files the host
// can inspect for watch-mode deduplication before calling Sync.
type Plan struct {
	Create     *agentpb.CreateContainerRequest
	Manifest   *agentpb.FileSyncManifest
	localFiles map[string]string
	reporter   Reporter
}

// Sync transfers only changes. Local files whose contents no longer match
// the manifest cause the transfer to fail before their commit message.
func (p *Plan) Sync(ctx context.Context, conn *grpcclient.AgentConnection) error {
	if err := p.reporter.sync(ctx, conn, p.Create.AppName, p.Manifest, p.localFiles); err != nil {
		return fmt.Errorf("syncing files: %w", err)
	}
	return nil
}

// ErrTargetMismatch identifies a native target or architecture mismatch.
var ErrTargetMismatch = errors.New("project/target mismatch")

// ValidateCommand checks run.command requirements before any file transfer.
func ValidateCommand(cfg *appconfig.AppConfig, version *agentpb.GetAgentVersionResponse) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if cfg.Run == nil || cfg.Run.Command == "" {
		return errors.New("native-process requires run.command")
	}
	if version.GetOs() != appconfig.PlatformDarwin {
		return fmt.Errorf("%w: run.command requires a native Darwin agent target", ErrTargetMismatch)
	}
	if !slices.Contains(version.GetFeatureset(), "native-process") {
		return errors.New("this Mac agent does not support run.command; update Wendy Agent on the target Mac to a version advertising native-process, then run again")
	}
	return nil
}

// Plan builds and hashes a resolved native project. It normalizes the platform
// and Brewfile on cfg for hosts which reuse that configuration at startup.
func (b Builder) Plan(ctx context.Context, cfg *appconfig.AppConfig, req deploy.Request, kind string, version *agentpb.GetAgentVersionResponse) (*Plan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var cmd string
	var entries []fileSyncEntry
	var err error
	switch kind {
	case "native-process":
		if err := ValidateCommand(cfg, version); err != nil {
			return nil, err
		}
		if req.BuildType != "" || req.Product != "" || req.Debug {
			return nil, errors.New("run.command cannot be combined with build selections")
		}
		cfg.Platform = appconfig.PlatformDarwin
		cmd = cfg.Run.Command
		entries, err = projectinput.NativeCommandFiles(req.ProjectPath, cfg)
	case "swift", "xcode":
		osName, _, _ := strings.Cut(cfg.Platform, "/")
		if !strings.EqualFold(version.GetOs(), appconfig.PlatformDarwin) || (osName != "" && !strings.EqualFold(osName, appconfig.PlatformDarwin)) {
			return nil, fmt.Errorf("%w: %s requires a native Darwin target", ErrTargetMismatch, kind)
		}
		arch := version.GetCpuArchitecture()
		if arch == "" {
			arch = "arm64"
		}
		if arch != runtime.GOARCH {
			return nil, fmt.Errorf("%w: architecture mismatch: device is %s but host is %s", ErrTargetMismatch, arch, runtime.GOARCH)
		}
		check := b.Preflight
		if check == nil {
			check = buildpreflight.CheckToolchain
		}
		if err := check(ctx, req.ProjectPath, version); err != nil {
			return nil, err
		}
		if cfg.Platform == "" {
			cfg.Platform = appconfig.PlatformDarwin
		}
		if kind == "swift" {
			cmd, entries, err = b.buildSwift(ctx, cfg, req)
		} else {
			cmd, entries, err = b.buildXcode(ctx, req.ProjectPath, cfg)
		}
	default:
		return nil, fmt.Errorf("unsupported native build type %q", kind)
	}
	if err != nil {
		return nil, err
	}
	manifest, local, err := buildCombinedManifest(ctx, entries)
	if err != nil {
		return nil, fmt.Errorf("building local manifest: %w", err)
	}
	if kind == "native-process" && !path.IsAbs(cmd) {
		command := path.Clean(cmd)
		if !slices.ContainsFunc(manifest.Files, func(f *agentpb.FileSyncEntry) bool { return path.Clean(f.Path) == command && f.Mode&0111 != 0 }) {
			return nil, fmt.Errorf("run.command %q must be an executable in the synced files (use chmod +x for a script)", cmd)
		}
	}
	create := &agentpb.CreateContainerRequest{AppName: cfg.AppID, Cmd: cmd}
	if cfg.Run != nil {
		create.UserArgs = cfg.Run.Args
	}
	if err := ApplyConfig(cfg, create); err != nil {
		return nil, err
	}
	return &Plan{Create: create, Manifest: manifest, localFiles: local, reporter: b.Reporter}, nil
}

// ApplyConfig refreshes the normalized manifest before container creation,
// preserving caller-supplied environment and restart overrides.
func ApplyConfig(cfg *appconfig.AppConfig, create *agentpb.CreateContainerRequest) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshaling app config: %w", err)
	}
	create.AppConfig = data
	if create.Env == nil {
		create.Env = projectenv.Resolve(cfg)
	}
	if create.RestartPolicy == nil {
		create.RestartPolicy = projectenv.RestartPolicy(cfg)
	}
	if cfg.Run != nil && cfg.Run.Cwd != "" {
		create.WorkingDir = cfg.Run.Cwd
	}
	return nil
}
