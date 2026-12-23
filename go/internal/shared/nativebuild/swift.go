package nativebuild

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
	"github.com/wendylabsinc/wendy/go/internal/shared/swifttoolchain"
)

func (b Builder) buildSwift(ctx context.Context, cfg *appconfig.AppConfig, req deploy.Request) (string, []fileSyncEntry, error) {
	cwd := req.ProjectPath
	var product string
	var err error
	if b.SwiftProduct != nil {
		product, err = b.SwiftProduct(ctx, cwd, req.Product)
	} else {
		product, err = swifttoolchain.FindProduct(ctx, cwd, req.Product, true)
	}
	if err != nil {
		return "", nil, err
	}
	if err := checkProductName(product); err != nil {
		return "", nil, err
	}
	buildConfig := "release"
	if req.Debug {
		buildConfig = "debug"
	}
	b.Reporter.log("Building Swift project locally...")
	cmd := exec.CommandContext(ctx, "swift", "build", "-c", buildConfig)
	cmd.Dir = cwd
	cmd.Stdout = req.Progress
	cmd.Stderr = req.Progress
	if b.Stderr != nil {
		cmd.Stderr = b.Stderr
	}
	if err := buildprocess.Run(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, fmt.Errorf("swift build failed: %w", err)
	}
	b.Reporter.log("Build completed.")
	dir, err := swiftBuildBinPath(ctx, cwd, buildConfig)
	if err != nil {
		return "", nil, err
	}
	binary := filepath.Join(dir, product)
	if _, err := os.Stat(binary); err != nil {
		return "", nil, fmt.Errorf("binary not found at %s: %w", binary, err)
	}
	entries, err := assembleSwiftPMSyncEntries(binary, cwd, cfg)
	return product, entries, err
}

func swiftBuildBinPath(ctx context.Context, cwd, buildConfig string) (string, error) {
	showBinCmd := exec.CommandContext(ctx, "swift", "build", "-c", buildConfig, "--show-bin-path")
	showBinCmd.Dir = cwd
	out, err := buildprocess.CombinedOutput(ctx, showBinCmd)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fmt.Errorf("swift build -c %s --show-bin-path: %w\n%s", buildConfig, err, string(out))
	}

	binDir := strings.TrimSpace(string(out))
	if binDir == "" {
		return "", fmt.Errorf("swift build --show-bin-path returned an empty path")
	}
	return binDir, nil
}
