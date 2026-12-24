package litefirmware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/litebuild"
)

// CacheRoot is the shared source, build and answers cache.
func CacheRoot() (string, error) {
	dir, err := config.CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "wendy-lite-build"), nil
}

// IncompatibleError identifies a source with a missing or unreadable
// master configuration. Hosts may offer their own version selection UI.
type IncompatibleError struct {
	Source litebuild.Source
	Err    error
}

func (e *IncompatibleError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("Wendy Lite %s has no master configuration", e.Source)
	}
	return fmt.Sprintf("Wendy Lite %s has an incompatible master configuration: %v", e.Source, e.Err)
}
func (e *IncompatibleError) Unwrap() error { return e.Err }

// OpenFolder resolves the requested Wendy Lite version at url
// (see litebuild.ResolveSource) and returns its build folder and source.
// Its progress goes to out. It locks the build cache
// first: release unlocks it, and calling it more than once is harmless. It
// checks that the version has a master configuration that the configurator loads
// (checkLiteBuildSource): a version without it changes nothing in the
// cache. Then it removes the old build folders
// (litebuild.PruneBuildFolders), and reuses or clones the folder of the
// commit (litebuild.PrepareSources).
func OpenFolder(ctx context.Context, root string, out io.Writer, warnf func(string, ...any), url string, nightly bool, version string) (dir string, src litebuild.Source, release func(), err error) {
	if err := ctx.Err(); err != nil {
		return "", src, nil, err
	}
	if out == nil {
		out = io.Discard
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", litebuild.Source{}, nil, err
	}
	// One lock for the cache: the cleanup removes folders that another
	// build could use.
	unlock, err := flock.Acquire(filepath.Join(root, ".lock"), 0)
	if errors.Is(err, flock.ErrTimeout) {
		return "", litebuild.Source{}, nil, fmt.Errorf("another Wendy Lite build is running (it uses %s): wait until it ends", root)
	}
	if err != nil {
		return "", litebuild.Source{}, nil, fmt.Errorf("locking the Wendy Lite build cache %s: %w", root, err)
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()

	fmt.Fprintf(out, "Looking up %s at %s...\n", liteBuildRequest(nightly, version), url)
	src, err = litebuild.ResolveSource(ctx, url, nightly, version)
	if err != nil {
		return "", litebuild.Source{}, nil, err
	}
	if err := checkLiteBuildSource(ctx, root, url, src); err != nil {
		return "", litebuild.Source{}, nil, err
	}
	logf := func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }
	if warnf == nil {
		warnf = logf
	}
	litebuild.PruneBuildFolders(root, src.Commit, logf, warnf)
	dir, err = litebuild.PrepareSources(ctx, root, url, src, logf)
	if err != nil {
		return "", litebuild.Source{}, nil, err
	}
	return dir, src, unlock, nil
}

// liteBuildRequest names the Wendy Lite version that nightly and version
// ask for, before litebuild.ResolveSource resolves it.
func liteBuildRequest(nightly bool, version string) string {
	switch {
	case nightly:
		return "the latest Wendy Lite nightly tag"
	case version != "":
		return "wendy-lite " + version
	}
	return "the latest Wendy Lite release"
}

// checkLiteBuildSource checks that src, a version of the wendy-lite
// repository at url, has a master configuration that the configurator loads: the
// versions without it are older than the configurator, a newer format needs
// a newer configurator, and a content that the configurator rejects may need one too. It
// reads the file in the build folder of src in root when the folder has it,
// else the file of src at url.
func checkLiteBuildSource(ctx context.Context, root, url string, src litebuild.Source) error {
	folder := filepath.Join(root, litebuild.BuildFolderName(src.Commit))
	data, err := os.ReadFile(litebuild.MasterConfPath(folder))
	if err != nil {
		var found bool
		data, found, err = litebuild.LookupMasterConf(ctx, url, src.Commit)
		if err != nil {
			return err
		}
		if !found {
			return &IncompatibleError{Source: src}
		}
	}
	if _, err := litebuild.Load(data, litebuild.MasterConfFile); litebuild.IsConfigError(err) {
		return &IncompatibleError{Source: src, Err: err}
	}
	return nil
}
