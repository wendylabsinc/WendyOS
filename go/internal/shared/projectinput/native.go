package projectinput

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

// SyncEntry pairs an absolute local path with its effective remote destination.
//   - If LocalPath is a regular file, RemotePath is the full agent-relative path.
//   - If LocalPath is a directory, RemotePath is the agent-relative prefix (may be empty).
type SyncEntry struct {
	LocalPath  string // absolute path on the developer's machine (file or dir)
	RemotePath string // agent-relative path (full path for file; prefix for dir)
}

// EffectiveRemotePath applies a file destination override or keeps its relative path.
func EffectiveRemotePath(path, to string) string {
	if to != "" {
		return to
	}
	return strings.TrimPrefix(path, "./")
}

// NativeCommandFiles plans file sync for a project with run.command. It
// resolves implicit support files and normalizes cfg.Brewfile for the agent.
func NativeCommandFiles(cwd string, cfg *appconfig.AppConfig) ([]SyncEntry, error) {
	var entries []SyncEntry
	for _, f := range cfg.Files {
		remote := EffectiveRemotePath(f.Path, f.To)
		if !appconfig.SafeNativeRelativePath(remote, true) {
			return nil, fmt.Errorf("synced destination %q must remain inside the app directory", remote)
		}
		entries = append(entries, SyncEntry{LocalPath: filepath.Join(cwd, f.Path), RemotePath: remote})
	}
	// Preserve declared mappings. Only add an implicit support file when the
	// same destination isn't already supplied by its file/directory entry.
	add := func(name string, required bool) error {
		candidate := SyncEntry{LocalPath: filepath.Join(cwd, name), RemotePath: path.Clean(name)}
		for _, e := range entries {
			coverage, err := syncEntryCoversBrewfile(e, candidate)
			if err != nil {
				return err
			}
			if coverage.covered {
				return nil
			}
		}
		if _, err := os.Stat(candidate.LocalPath); err != nil {
			if !required && os.IsNotExist(err) {
				return nil
			}
			return err
		}
		entries = append(entries, candidate)
		return nil
	}
	if err := add("wendy.json", true); err != nil {
		return nil, err
	}
	if err := add("sandbox.sb", false); err != nil {
		return nil, err
	}
	if !path.IsAbs(cfg.Run.Command) {
		if err := add(cfg.Run.Command, true); err != nil {
			return nil, fmt.Errorf("run.command: %w", err)
		}
	}
	return AppendNativeBrewfile(entries, cwd, cfg)
}

const defaultNativeBrewfile = "Brewfile.wendy"

// AppendNativeBrewfile adds the dependency manifest unless a declared mapping
// already includes it. Conflicting destinations are rejected.
func AppendNativeBrewfile(entries []SyncEntry, cwd string, appCfg *appconfig.AppConfig) ([]SyncEntry, error) {
	entry, err := NativeBrewfile(cwd, appCfg)
	if err != nil || entry == nil {
		return entries, err
	}

	for _, existing := range entries {
		coverage, err := syncEntryCoversBrewfile(existing, *entry)
		if err != nil {
			return entries, err
		}
		if !coverage.covered {
			continue
		}
		if coverage.sameSource {
			return entries, nil
		}
		return entries, fmt.Errorf(
			"brewfile %q conflicts with another synced file at %q; remove the duplicate files entry or point brewfile at the same source",
			appCfg.Brewfile,
			entry.RemotePath,
		)
	}

	return append(entries, *entry), nil
}

// NativeBrewfile returns the file-sync entry for a native Mac
// Brewfile and updates appCfg.Brewfile to the exact remote path the agent will
// use after sync.
func NativeBrewfile(cwd string, appCfg *appconfig.AppConfig) (*SyncEntry, error) {
	if appCfg == nil {
		return nil, nil
	}

	configured := strings.TrimSpace(appCfg.Brewfile)
	if configured == "" {
		localPath := filepath.Join(cwd, defaultNativeBrewfile)
		if err := checkRegularBrewfile(localPath); err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("checking %s: %w", defaultNativeBrewfile, err)
		}
		appCfg.Brewfile = defaultNativeBrewfile
		return &SyncEntry{LocalPath: localPath, RemotePath: defaultNativeBrewfile}, nil
	}

	localPath := filepath.Join(cwd, configured)
	if err := checkRegularBrewfile(localPath); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("brewfile %q declared in wendy.json does not exist", configured)
		}
		return nil, fmt.Errorf("checking brewfile %q: %w", configured, err)
	}

	remotePath := EffectiveRemotePath(configured, "")
	if !appconfig.IsSafeRelativeBrewfilePath(remotePath) {
		return nil, fmt.Errorf("brewfile path must be relative and must not contain '.', '..', or empty components")
	}
	appCfg.Brewfile = remotePath
	return &SyncEntry{LocalPath: localPath, RemotePath: remotePath}, nil
}

func checkRegularBrewfile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("must be a regular file, got %s", info.Mode().Type())
	}
	return nil
}

type brewfileCoverage struct {
	covered    bool
	sameSource bool
}

func syncEntryCoversBrewfile(existing, brewfile SyncEntry) (brewfileCoverage, error) {
	info, err := os.Lstat(existing.LocalPath)
	if err != nil {
		return brewfileCoverage{}, fmt.Errorf("checking synced file %s: %w", existing.LocalPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if existing.RemotePath == brewfile.RemotePath {
			return brewfileCoverage{covered: true, sameSource: false}, nil
		}
		return brewfileCoverage{}, nil
	}

	if !info.IsDir() {
		if existing.RemotePath != brewfile.RemotePath {
			return brewfileCoverage{}, nil
		}
		same, err := sameLocalFile(existing.LocalPath, brewfile.LocalPath)
		if err != nil {
			return brewfileCoverage{}, err
		}
		return brewfileCoverage{covered: true, sameSource: same}, nil
	}

	rel, ok := RemotePathRelativeToPrefix(brewfile.RemotePath, existing.RemotePath)
	if !ok {
		return brewfileCoverage{}, nil
	}

	candidate := filepath.Join(existing.LocalPath, rel)
	candidateInfo, err := os.Lstat(candidate)
	if err != nil {
		if os.IsNotExist(err) {
			return brewfileCoverage{}, nil
		}
		return brewfileCoverage{}, fmt.Errorf("checking synced brewfile source %s: %w", candidate, err)
	}
	if !candidateInfo.Mode().IsRegular() {
		return brewfileCoverage{}, nil
	}

	same, err := sameLocalFile(candidate, brewfile.LocalPath)
	if err != nil {
		return brewfileCoverage{}, err
	}
	currentInfo, err := os.Lstat(existing.LocalPath)
	if err != nil || !currentInfo.IsDir() || !os.SameFile(info, currentInfo) {
		return brewfileCoverage{}, nil
	}
	return brewfileCoverage{covered: true, sameSource: same}, nil
}

// RemotePathRelativeToPrefix returns the path below a remote directory mapping.
func RemotePathRelativeToPrefix(remotePath, prefix string) (string, bool) {
	remotePath = strings.TrimPrefix(remotePath, "./")
	prefix = strings.TrimPrefix(prefix, "./")
	if prefix == "" {
		return remotePath, remotePath != ""
	}
	if remotePath == prefix {
		return "", false
	}
	prefixWithSlash := prefix + "/"
	if !strings.HasPrefix(remotePath, prefixWithSlash) {
		return "", false
	}
	return strings.TrimPrefix(remotePath, prefixWithSlash), true
}

func sameLocalFile(a, b string) (bool, error) {
	aInfo, err := os.Lstat(a)
	if err != nil {
		return false, fmt.Errorf("checking synced brewfile source %s: %w", a, err)
	}
	if !aInfo.Mode().IsRegular() {
		return false, nil
	}
	bInfo, err := os.Lstat(b)
	if err != nil {
		return false, fmt.Errorf("checking brewfile source %s: %w", b, err)
	}
	if !bInfo.Mode().IsRegular() {
		return false, nil
	}
	return os.SameFile(aInfo, bInfo), nil
}
