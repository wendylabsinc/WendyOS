package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/oshealth"
	"github.com/wendylabsinc/wendy/go/internal/shared/releaseregistry"
)

// The updater waits for approval after verifying the inactive root, before
// writing pending state, preparing firmware or changing the next boot.
type driverGate func(context.Context, string) error

// DriverSlotStager reserves the driver store until the update RPC finishes.
type DriverSlotStager interface {
	beginDriverUpdate(context.Context, string, func(string)) (driverGate, func(), error)
}

// A v2 client can delay reboot. Keep the approved files in place during
// that interval, including across an agent restart.
func (s *DriverService) beginDriverChange() bool {
	if !s.ota.TryRLock() {
		return false
	}
	if osUpdateStagedThisBoot(oshealth.DefaultStateDir) {
		s.ota.RUnlock()
		return false
	}
	return true
}

func prepareDriverGate(ctx context.Context, d DriverSlotStager, url string, allowLoss bool, progress func(string, int32)) (driverGate, func(), error) {
	if d == nil || allowLoss {
		return nil, func() {}, nil
	}
	percent := int32(0)
	gate, release, err := d.beginDriverUpdate(ctx, url, func(msg string) { progress(msg, percent) })
	percent = 99
	return gate, release, err
}

func (s *DriverService) beginDriverUpdate(ctx context.Context, url string, report func(string)) (driverGate, func(), error) {
	s.ota.Lock()
	names, err := s.addonsPinningAKernel()
	if err != nil {
		s.ota.Unlock()
		return nil, nil, err
	}

	if len(names) == 0 {
		return nil, s.ota.Unlock, nil
	}
	supported, err := s.supportsDriverGate(ctx)
	if err != nil {
		s.ota.Unlock()
		return nil, nil, fmt.Errorf("checking updater driver support: %w", err)
	}
	// For a published artifact, fail known-bad rebuilds before writing the
	// inactive slot. Missing or ambiguous metadata defers to the mounted image.
	if path := releaseregistry.ArtifactPath(s.registryOrigin, url); path != "" {
		if err := s.preflightDrivers(ctx, url, path, names, report); err != nil {
			s.ota.Unlock()
			return nil, nil, err
		}
	}
	if !supported {
		const warning = "Warning: this WendyOS build cannot verify drivers in the new slot before reboot. Continuing with preflight checks only."
		s.logger.Warn(warning)
		report(warning)
		return nil, s.ota.Unlock, nil
	}
	return func(ctx context.Context, root string) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		target, err := targetKernel(root)
		if err != nil {
			return err
		}
		err = s.ensureDrivers(ctx, url, target, names, nil, report)
		if err != nil {
			return err
		}
		// Never prune a bucket until every driver in this update has been checked.
		s.mu.Lock()
		s.pruneStore(target)
		s.mu.Unlock()
		return ctx.Err()
	}, s.ota.Unlock, nil
}

func (s *DriverService) preflightDrivers(ctx context.Context, url, path string, names []string, report func(string)) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	dm, err := s.fetchRegistryDevice(ctx, path)
	if err != nil {
		// Offline updates can have all required files locally.
		return ctx.Err()
	}
	var selected *registryVersion
	for _, v := range dm.Versions {
		if !publishes(v, path) {
			continue
		}
		if selected != nil {
			return nil
		}
		selected = &v
	}
	if selected == nil {
		return nil
	}
	v := *selected
	kernel := ""
	for _, e := range v.Extensions {
		if e.KernelVersion == "" {
			continue
		}
		if kernel != "" && kernel != e.KernelVersion {
			return nil
		}
		kernel = e.KernelVersion
	}
	if kernel == "" {
		return nil
	}
	if kernel == unpinnedKernelDir {
		return errors.New("reserved kernel name in release manifest")
	}
	if err := validateKernelDir(kernel); err != nil {
		return err
	}
	return s.ensureDrivers(ctx, url, kernel, names, dm, report)
}

// WendyOS uses a merged /usr. Never follow an absolute /lib symlink into
// the running system or guess between multiple kernel trees.
func targetKernel(root string) (string, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer r.Close()
	d, err := r.Open("usr/lib/modules")
	if os.IsNotExist(err) {
		d, err = r.Open("lib/modules")
	}
	if err != nil {
		return "", fmt.Errorf("target modules: %w", err)
	}
	defer d.Close()
	dirs, err := d.ReadDir(-1)
	if err != nil {
		return "", err
	}
	kernel := ""
	for _, e := range dirs {
		if !e.IsDir() {
			continue
		}
		if kernel != "" || e.Name() == unpinnedKernelDir || validateKernelDir(e.Name()) != nil {
			return "", errors.New("ambiguous or invalid target kernel")
		}
		kernel = e.Name()
	}
	if kernel == "" {
		return "", errors.New("target has no kernel modules directory")
	}
	return kernel, nil
}

// Return the first path boot will link, even when its contents are invalid.
func (s *DriverService) targetCopy(kernel, name string) (string, error) {
	for _, path := range []string{s.rawPath(kernel, name), s.rawPath("", name), filepath.Join(s.enabledDir, name+".raw")} {
		if info, err := os.Stat(path); err == nil {
			if !info.Mode().IsRegular() {
				return path, errors.New("invalid driver file")
			}
			return path, verifyImageKernel(path, name, kernel, kernel)
		} else if !os.IsNotExist(err) {
			return path, err
		}
	}
	return "", nil
}

func (s *DriverService) ensureDrivers(ctx context.Context, url, target string, names []string, dm *registryDevice, report func(string)) error {
	path := releaseregistry.ArtifactPath(s.registryOrigin, url)

	var fetchErr error
	var failures []error
	fail := func(name string, reason error) {
		err := fmt.Errorf("driver add-on %s not staged for kernel %s: %w", name, target, reason)
		s.logger.Warn(err.Error(), zap.String("name", name))
		failures = append(failures, err)
		report(err.Error())
	}
	for _, name := range names {
		if err := validateDriverName(name); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		copyPath, invalid := s.targetCopy(target, name)
		if invalid != nil && path == "" {
			fail(name, fmt.Errorf("update outside the registry, unusable local driver: %w", invalid))
			continue
		}
		if copyPath != "" && invalid == nil {
			continue
		}
		if path == "" {
			fail(name, errors.New("the update is not from the release registry and no usable local driver was found"))
			continue
		}
		if dm == nil && fetchErr == nil {
			dm, fetchErr = s.fetchRegistryDevice(ctx, path)
		}
		if fetchErr != nil {
			fail(name, fetchErr)
			continue
		}
		e, n := pickRebuild(dm, name, target, path)
		switch {
		case n > 1:
			fail(name, fmt.Errorf("the manifest has %d rebuilds for kernel %s", n, target))
			continue
		case !releaseListed(dm, path):
			fail(name, errors.New("the update is not listed in the release manifest"))
			continue
		case n == 0:
			fail(name, fmt.Errorf("no rebuild published for kernel %s", target))
			continue
		}
		if err := s.stageRebuild(ctx, e); err != nil {
			fail(name, err)
			continue
		}
		if p, err := s.targetCopy(target, name); err != nil || p == "" {
			fail(name, errors.New("no usable driver after staging"))
			continue
		}
		report(fmt.Sprintf("staged driver add-on %s for kernel %s", name, target))
	}
	if len(failures) > 0 {
		return fmt.Errorf("%w (use --no-drivers to accept driver loss)", errors.Join(failures...))
	}
	return ctx.Err()
}

func writeDriverConf(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// Persist new kernel buckets and their parents up to the /data mount.
func syncDriverDirs(paths ...string) error {
	seen := map[string]bool{}
	for _, path := range paths {
		for i := 0; i < 4; i++ {
			path = filepath.Dir(path)
			if seen[path] {
				break
			}
			if err := fsyncDir(path); err != nil {
				return err
			}
			seen[path] = true
		}
	}
	return nil
}
