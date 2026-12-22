package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	goruntime "runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
	"github.com/wendylabsinc/wendy/go/osimage"
	"github.com/wendylabsinc/wendy/go/simulator"
)

func simulatorBackend() simulator.Backend {
	b := newSimulatorBackend(vm.NewStore, fetchMCPSimulatorImage)
	b.Start = func(ctx context.Context, name string) (*simulator.Info, error) {
		picked, err := connectSimulatorChoice(ctx, &simulatorChoice{Name: name}, true)
		if err != nil {
			return nil, err
		}
		defer picked.Close()
		store, err := vm.NewStore()
		if err != nil {
			return nil, err
		}
		return simulator.Inspect(store, name)
	}
	b.UpdateAgent = updateMCPSimulatorAgent
	b.Viewer = func(ctx context.Context, name string) (*simulator.Viewer, error) {
		if err := vm.ValidName(name); err != nil {
			return nil, err
		}
		_, profile, port, err := robotEndpoint(ctx, name)
		if err != nil {
			return nil, err
		}
		state, err := readRobotStatus(ctx, port)
		if err != nil {
			return nil, err
		}
		if err = state.Matches(name, profile); err != nil {
			return nil, err
		}
		return &simulator.Viewer{Name: name, Profile: profile.Kind, URL: robotURL(port), Ready: state.Ready, Healthy: state.Healthy, Mode: state.Mode}, nil
	}
	return b
}

type simulatorImageResolver func(context.Context, vm.Arch, string) (string, string, func(), error)

func newSimulatorBackend(newStore func() (*vm.Store, error), resolve simulatorImageResolver) simulator.Backend {
	return simulator.NewBackend(newStore, func(ctx context.Context, store *vm.Store, opts simulator.CreateOptions) (*simulator.Info, error) {
		return createMCPSimulator(ctx, store, opts, resolve)
	})
}

func createMCPSimulator(ctx context.Context, store *vm.Store, opts simulator.CreateOptions, resolve simulatorImageResolver) (*simulator.Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := store.CheckCreatable(opts.Name); err != nil {
		return nil, err
	}
	if vm.IsLiteProfile(opts.Profile) {
		return createLiteSimulator(ctx, store, opts)
	}
	arch, err := resolveCreateArch(opts.Arch, opts.Image, goruntime.GOOS)
	if err != nil {
		return nil, err
	}
	diskBytes, err := vmDiskBytes(opts.DiskGiB)
	if err != nil {
		return nil, err
	}
	var profile *vm.RobotProfile
	if opts.Profile != "generic" {
		runtime, err := robotRuntimeForKind(opts.Profile)
		if err != nil {
			return nil, err
		}
		p, err := vm.NewRobotProfile(opts.Profile, runtime.sourceDigest(), runtime.policyBundle)
		if err != nil {
			return nil, err
		}
		profile = &p
	}
	path, version, source := opts.Image, "", "local"
	if path == "" {
		var cleanup func()
		var err error
		path, version, cleanup, err = resolve(ctx, arch, opts.Version)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		source = "release"
	}
	stat, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() == 0 {
		return nil, fmt.Errorf("image must be a nonempty regular file")
	}
	stream, err := openLocalImageStream(path)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	if err := checkVMImageSpace(store.DiskPath(opts.Name), stream.uncompressedSize); err != nil {
		return nil, err
	}
	meta := vm.Meta{Arch: arch, ImageVersion: version, ImageSource: source}
	reader := simulatorContextReader{ctx: ctx, reader: stream}
	if err := store.CreateFromWithRobotProfile(opts.Name, reader, stream.uncompressedSize, diskBytes, meta, profile); err != nil {
		return nil, vmStorageError(err, store.DiskPath(opts.Name), stream.uncompressedSize, diskBytes)
	}
	return simulator.Inspect(store, opts.Name)
}

// The standalone CLI's downloader owns a terminal progress program. MCP uses
// explicit contexts and file streams so stdout remains the JSON-RPC channel.
func fetchMCPSimulatorImage(ctx context.Context, arch vm.Arch, version string) (string, string, func(), error) {
	manifest, err := osimage.FetchCatalog(ctx)
	if err != nil {
		return "", "", nil, err
	}
	board := arch.BoardID()
	device, exists := manifest.Devices[board]
	if !exists {
		return "", "", nil, fmt.Errorf("no published %s image; provide a local image", board)
	}
	if version == "" {
		version = device.Latest
	}
	if version == "" {
		return "", "", nil, fmt.Errorf("no stable simulator release published; provide a version or local image")
	}
	dm, err := osimage.FetchManifest(ctx, device.ManifestPath)
	if err != nil {
		return "", "", nil, err
	}
	info, err := osimage.ResolveImage(dm, version, vmStorageKey)
	if err != nil {
		return "", "", nil, err
	}
	dir, err := osCacheDir()
	if err != nil {
		return "", "", nil, err
	}
	path, cleanup, err := resolveVMImageWith(dir, info,
		func(info *imageInfo) (string, error) { return downloadMCPSimulatorImage(ctx, dir, info.DownloadURL) },
		func(path, digest string) error { return verifyMCPSimulatorImage(ctx, path, digest) })
	return path, version, cleanup, err
}

func downloadMCPSimulatorImage(ctx context.Context, dir, url string) (path string, retErr error) {
	return downloadMCPSimulatorImageWithLimit(ctx, dir, url, 0)
}

// A positive maxBytes bounds both the declared response size and streamed data.
// The transfer has no deadline: it follows imageDownloadPolicy, like an OS image.
func downloadMCPSimulatorImageWithLimit(ctx context.Context, dir, url string, maxBytes int64) (path string, retErr error) {
	f, err := os.CreateTemp(dir, "simulator-*.image")
	if err != nil {
		return "", err
	}
	path = f.Name()
	defer func() {
		if err := f.Close(); retErr == nil {
			retErr = err
		}
		if retErr != nil {
			_ = os.Remove(path)
			path = ""
		}
	}()
	err = downloadResumable(ctx, url, f, maxBytes, nil)
	var status downloadStatusError
	switch {
	case err == nil:
		return path, nil
	case errors.As(err, &status):
		return path, fmt.Errorf("simulator image download returned HTTP %d", int(status))
	case errors.Is(err, errDownloadTooLarge):
		return path, fmt.Errorf("simulator image %w", err)
	}
	return path, fmt.Errorf("downloading simulator image: %w", err)
}

func verifyMCPSimulatorImage(ctx context.Context, path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, simulatorContextReader{ctx: ctx, reader: f}); err != nil {
		return err
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); actual != digest {
		return fmt.Errorf("simulator image checksum mismatch: got %s, expected %s", actual, digest)
	}
	return nil
}

type simulatorContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r simulatorContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.reader.Read(p)
	if err == io.EOF && r.ctx.Err() != nil {
		err = r.ctx.Err()
	}
	return n, err
}
