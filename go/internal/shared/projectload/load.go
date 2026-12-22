// Package projectload prepares a project for deployment without selecting a
// device, starting a build, changing the process directory or prompting.
package projectload

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/release"
)

// Project contains the resolved inputs to one deployment. The caller owns
// Config. For Compose, Config is nil because the Compose loader handles the
// optional companion manifest and builds individual service configurations.
type Project struct {
	Dir       string
	Type      string
	BuildHost string
	Config    *appconfig.AppConfig
	Warnings  []string
	Created   bool
}

// Load prepares a detached deployment using the saved build host. A missing
// wendy.json is created as for a noninteractive confirmed run. Validation,
// including any requested readiness or debugger checks, precedes the build.
// Callers should perform their device-specific preflight before calling Load.
func Load(ctx context.Context, req deploy.Request) (*Project, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.ProjectPath) == "" {
		return nil, errors.New("project path required")
	}
	dir, err := WorkingDir(req.ProjectPath)
	if err != nil {
		return nil, fmt.Errorf("resolving working directory: %w", err)
	}
	host, err := DefaultBuildHost()
	if err != nil {
		return nil, err
	}
	if req.WaitReady {
		if err := CheckWaitReadyHost(host); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening project directory: %w", err)
	}
	defer root.Close()
	cfg, data, readErr := readManifest(root)
	kind, err := projectinput.ResolveBuildType(dir, req.BuildType, cfg)
	if err != nil {
		return nil, err
	}
	p := &Project{Dir: dir, Type: kind, BuildHost: host}
	if kind == "compose" {
		if err := CheckBuildHost(host, "Compose projects"); err != nil {
			return nil, err
		}
		if req.WaitReady {
			return nil, WaitReadyError("Compose projects")
		}
		return p, nil
	}
	if req.WaitReady {
		if err := checkWaitReadyType(dir, kind, req.BuildType); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errors.Is(readErr, os.ErrNotExist) {
		cfg, readErr = createConfig(root, dir, "wendy.json", nil)
		p.Created = readErr == nil
	}
	if readErr != nil {
		return nil, fmt.Errorf("loading wendy.json: %w", readErr)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid wendy.json: %w", err)
	}
	if err := release.CheckAppID(cfg.AppID); err != nil {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%v. Rename appId in wendy.json before publishing.", err))
	}
	if !p.Created {
		p.Warnings = append(p.Warnings, appconfig.ValidateJSON(data)...)
	}
	if req.WaitReady {
		if err := checkWaitReadyConfig(cfg); err != nil {
			return nil, err
		}
	}
	if req.Debug {
		if err := CheckDebugpy(dir, cfg); err != nil {
			return nil, err
		}
		ApplyDebugHostNetworking(cfg)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.Config = cfg
	return p, nil
}
