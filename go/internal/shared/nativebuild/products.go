package nativebuild

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
)

// Product names become both a source path component and a remote entry point.
func checkProductName(name string) error {
	if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name || strings.Contains(name, "\\") {
		return fmt.Errorf("invalid native product name %q", name)
	}
	return nil
}

func assembleSwiftPMSyncEntries(binaryPath, cwd string, appCfg *appconfig.AppConfig) ([]fileSyncEntry, error) {
	return assembleProduct(binaryPath, false, true, cwd, appCfg)
}

func assembleXcodeSyncEntries(productPath string, isApp bool, cwd string, appCfg *appconfig.AppConfig) ([]fileSyncEntry, error) {
	return assembleProduct(productPath, isApp, false, cwd, appCfg)
}

// A .app directory already contains its resources. Plain executables can
// have sibling bundles, plus .resources directories for SwiftPM.
func assembleProduct(binaryPath string, appBundle, swiftPM bool, cwd string, appCfg *appconfig.AppConfig) ([]fileSyncEntry, error) {
	entries := []fileSyncEntry{{
		LocalPath:  binaryPath,
		RemotePath: filepath.Base(binaryPath),
	}}

	if !appBundle {
		buildDir := filepath.Dir(binaryPath)
		siblings, err := os.ReadDir(buildDir)
		if err != nil {
			return nil, fmt.Errorf("reading build products directory %s: %w", buildDir, err)
		}
		for _, e := range siblings {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(name, ".bundle") && !(swiftPM && strings.HasSuffix(name, ".resources")) {
				continue
			}
			entries = append(entries, fileSyncEntry{
				LocalPath:  filepath.Join(buildDir, name),
				RemotePath: name,
			})
		}
	}

	// Include sandbox.sb if present.
	sandboxPath := filepath.Join(cwd, "sandbox.sb")
	if _, err := os.Stat(sandboxPath); err == nil {
		entries = append(entries, fileSyncEntry{
			LocalPath:  sandboxPath,
			RemotePath: "sandbox.sb",
		})
	}

	// Append user-declared files from wendy.json.
	for _, f := range appCfg.Files {
		localAbs := filepath.Join(cwd, f.Path)
		entries = append(entries, fileSyncEntry{
			LocalPath:  localAbs,
			RemotePath: projectinput.EffectiveRemotePath(f.Path, f.To),
		})
	}

	return projectinput.AppendNativeBrewfile(entries, cwd, appCfg)
}
