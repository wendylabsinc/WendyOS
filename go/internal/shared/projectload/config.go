package projectload

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/release"
)

// EnsureConfig loads a manifest or creates one using detected defaults.
// A nil confirm allows creation without prompting. Otherwise the callback
// receives the proposed app ID and may return an error to decline creation.
func EnsureConfig(path string, confirm func(string) error) (cfg *appconfig.AppConfig, created bool, err error) {
	cfg, err = appconfig.LoadFromFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		return cfg, false, err
	}
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	cfg, err = createConfig(root, dir, filepath.Base(path), confirm)
	return cfg, err == nil, err
}

func createConfig(root *os.Root, dir, name string, confirm func(string) error) (*appconfig.AppConfig, error) {
	id := release.AppIDFromName(filepath.Base(dir))
	if confirm != nil {
		if err := confirm(id); err != nil {
			return nil, err
		}
	}
	// Defaults follow on-disk markers even when a run selects a different
	// build system. A one-off override must not change the saved language.
	kind, _ := projectinput.DetectType(dir)
	cfg := &appconfig.AppConfig{
		AppID: id, Version: "0.1.0",
		Entitlements: []appconfig.Entitlement{{Type: appconfig.EntitlementNetwork}},
	}
	switch kind {
	case "python":
		cfg.Language = "python"
		cfg.Entitlements = append(cfg.Entitlements, appconfig.Entitlement{Type: appconfig.EntitlementGPU})
	case "swift", "xcode":
		cfg.Language = "swift"
	case "esp-idf":
		cfg.Platform = appconfig.PlatformWendyLite
		cfg.Entitlements = nil
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling config: %w", err)
	}
	// Never overwrite a file created during the prompt or follow a dangling
	// symlink out of the project directory.
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return nil, fmt.Errorf("writing wendy.json: %w", err)
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return nil, fmt.Errorf("writing wendy.json: %w", err)
	}
	return cfg, nil
}

// Detached requests may supply untrusted project directories. Keep both
// readiness inspection and the actual load under the selected root.
func readManifest(root *os.Root) (*appconfig.AppConfig, []byte, error) {
	info, err := root.Stat("wendy.json")
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("wendy.json must be a regular file")
	}
	data, err := root.ReadFile("wendy.json")
	if err != nil {
		return nil, nil, err
	}
	cfg, err := appconfig.LoadFromBytes(data)
	return cfg, data, err
}
