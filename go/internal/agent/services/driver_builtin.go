package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

const (
	maxSidecarBytes = 4096
	maxSidecarLines = 32
)

// builtinCopy is a driver add-on shipped inside the OS image, with the PCI IDs
// (lowercase vvvv:dddd) that make the boot script link it.
type builtinCopy struct {
	name, rawPath, version string
	pci                    []string
}

// parseBuiltinSidecar mirrors the boot script's builtin_eligible exactly: tokens split
// on space/tab only (so CRLF is malformed) and `read` drops NULs and a blank unterminated tail.
func parseBuiltinSidecar(r io.Reader) (version string, pci []string, err error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSidecarBytes+1))
	if err != nil {
		return "", nil, err
	}
	if len(data) > maxSidecarBytes {
		return "", nil, fmt.Errorf("sidecar exceeds %d bytes", maxSidecarBytes)
	}
	lines := strings.Split(strings.ReplaceAll(string(data), "\x00", ""), "\n")
	if strings.Trim(lines[len(lines)-1], " \t") == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > maxSidecarLines {
		return "", nil, fmt.Errorf("sidecar exceeds %d lines", maxSidecarLines)
	}
	for _, line := range lines {
		tok := strings.FieldsFunc(line, func(c rune) bool { return c == ' ' || c == '\t' })
		if len(tok) == 0 || strings.HasPrefix(tok[0], "#") {
			continue
		}
		switch tok[0] {
		case "version":
			if len(tok) != 2 || version != "" || !validVersionToken(tok[1]) {
				return "", nil, fmt.Errorf("bad version line %q", line)
			}
			version = tok[1]
		case "pci":
			if len(tok) != 2 || !validPCIID(tok[1]) {
				return "", nil, fmt.Errorf("bad pci line %q", line)
			}
			pci = append(pci, strings.ToLower(tok[1]))
		default:
			return "", nil, fmt.Errorf("unknown directive %q", tok[0])
		}
	}
	if len(pci) == 0 {
		return "", nil, errors.New("sidecar lists no pci id")
	}
	return version, pci, nil
}

func validVersionToken(s string) bool {
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '+', c == '~', c == '-':
		default:
			return false
		}
	}
	return s != ""
}

func validPCIID(s string) bool {
	if len(s) != 9 || s[4] != ':' {
		return false
	}
	for i, c := range []byte(s) {
		if i == 4 {
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// builtinCopies lists the image's bundled add-ons sorted by name, skipping
// (with a warning) any that is half present or has a malformed sidecar.
func (s *DriverService) builtinCopies() []builtinCopy {
	entries, _ := os.ReadDir(s.builtinDir) //nolint:errcheck // absent dir => none bundled
	var out []builtinCopy
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".raw"); ok {
			if _, err := os.Stat(filepath.Join(s.builtinDir, name+".conf")); err != nil {
				s.warnBuiltinOnce("skipping bundled driver add-on without its sidecar", name)
			}
			continue
		}
		name, ok := strings.CutSuffix(e.Name(), ".conf")
		if !ok {
			continue
		}
		if st, err := os.Stat(filepath.Join(s.builtinDir, e.Name())); err != nil || !st.Mode().IsRegular() {
			continue // a FIFO would block the open
		}
		raw := filepath.Join(s.builtinDir, name+".raw")
		if validateDriverName(name) != nil {
			s.warnBuiltinOnce("skipping bundled driver add-on with an invalid name", name)
			continue
		}
		if st, err := os.Stat(raw); err != nil || !st.Mode().IsRegular() {
			s.warnBuiltinOnce("skipping bundled driver add-on without its image", name)
			continue
		}
		f, err := os.Open(filepath.Join(s.builtinDir, e.Name()))
		if err != nil {
			s.warnBuiltinOnce("skipping bundled driver add-on: unreadable sidecar", name, zap.Error(err))
			continue
		}
		version, pci, err := parseBuiltinSidecar(f)
		f.Close()
		if err != nil {
			s.warnBuiltinOnce("skipping bundled driver add-on: malformed sidecar", name, zap.Error(err))
			continue
		}
		out = append(out, builtinCopy{name: name, rawPath: raw, version: version, pci: pci})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// warnBuiltinOnce logs a skipped bundled copy once per name and reason:
// ListDrivers is polled, and the image does not change while the agent runs.
func (s *DriverService) warnBuiltinOnce(msg, name string, fields ...zap.Field) {
	if _, seen := s.builtinWarned.LoadOrStore(msg+"\x00"+name, struct{}{}); seen {
		return
	}
	s.logger.Warn(msg, append([]zap.Field{zap.String("name", name)}, fields...)...)
}

func (s *DriverService) findBuiltin(name string) (builtinCopy, bool) {
	for _, b := range s.builtinCopies() {
		if b.name == name {
			return b, true
		}
	}
	return builtinCopy{}, false
}

// pciPresent reports whether any enumerated PCI device matches one of ids.
func (s *DriverService) pciPresent(ids []string) bool {
	devs, _ := filepath.Glob(filepath.Join(s.pciDevicesDir, "*")) //nolint:errcheck // only ErrBadPattern
	for _, d := range devs {
		v, errV := os.ReadFile(filepath.Join(d, "vendor"))
		dev, errD := os.ReadFile(filepath.Join(d, "device"))
		if errV != nil || errD != nil {
			continue
		}
		id := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(string(v)), "0x")) + ":" +
			strings.ToLower(strings.TrimPrefix(strings.TrimSpace(string(dev)), "0x"))
		for _, want := range ids {
			if id == want {
				return true
			}
		}
	}
	return false
}

func (s *DriverService) builtinDisabled(name string) bool {
	_, err := os.Stat(filepath.Join(s.disabledDir, name))
	return err == nil
}

// shadowedByData follows the boot script's precedence: a /data copy of the
// same name in any lookup location wins over the bundled one.
func (s *DriverService) shadowedByData(name string) bool {
	for _, dir := range []string{
		filepath.Join(s.enabledDir, s.unameR()),
		filepath.Join(s.enabledDir, unpinnedKernelDir),
		s.enabledDir,
	} {
		if path := filepath.Join(dir, name+".raw"); fileExists(path) && !s.hiddenFallback(path, name) {
			return true
		}
	}
	return false
}

// builtinActive reports whether the bundled copy is the driver running now;
// loaded is a moduleSet of the resident modules.
func (s *DriverService) builtinActive(b builtinCopy, loaded map[string]bool) bool {
	return !s.builtinDisabled(b.name) && !s.shadowedByData(b.name) && s.payloadActive(b.name, b.rawPath) &&
		allModulesLoaded(s.declaredModules(b.name), loaded)
}

// inUseBuiltins names the bundled copies the boot script links for a present
// card, running or not: an image without them would leave the card driverless.
func (s *DriverService) inUseBuiltins() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	copies := s.builtinCopies()
	if len(copies) == 0 {
		return nil
	}
	var names []string
	for _, b := range copies {
		if s.pciPresent(b.pci) && !s.builtinDisabled(b.name) && !s.shadowedByData(b.name) {
			names = append(names, b.name)
		}
	}
	return names
}

// syncDirFn is a seam so tests can fail the persist step.
var syncDirFn = fsyncDir

// setBuiltinDisabled creates or removes the marker that keeps the bundled copy
// off; removing an absent marker is not an error.
func (s *DriverService) setBuiltinDisabled(name string, disabled bool) error {
	path := filepath.Join(s.disabledDir, name)
	if disabled {
		var created []string
		for dir := s.disabledDir; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				break
			}
			created = append(created, dir)
		}
		if err := os.MkdirAll(s.disabledDir, 0o755); err != nil {
			return fmt.Errorf("preparing disabled-driver dir: %w", err)
		}
		// A new directory survives a power cut only once its parent is synced.
		for _, dir := range created {
			if err := syncDirFn(filepath.Dir(dir)); err != nil {
				return fmt.Errorf("syncing disabled-driver dir: %w", err)
			}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("disabling %s: %w", name, err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("disabling %s: %w", name, err)
		}
	} else if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("enabling %s: %w", name, err)
	}
	// Removing from a directory that was never created has nothing to persist.
	if err := syncDirFn(s.disabledDir); err != nil && !(!disabled && errors.Is(err, os.ErrNotExist)) {
		return fmt.Errorf("syncing disabled-driver dir: %w", err)
	}
	return nil
}

// restoreBuiltinMarker is the rollback form: best effort, the caller is
// already reporting a failure.
func (s *DriverService) restoreBuiltinMarker(name string, disabled bool) {
	if err := s.setBuiltinDisabled(name, disabled); err != nil {
		s.logger.Warn("restoring disabled marker failed", zap.String("name", name), zap.Error(err))
	}
}

// EnableBuiltinDriver drops the removal marker and every /data copy (flat layout
// included) so the bundled add-on takes over again, without a download.
func (s *DriverService) EnableBuiltinDriver(req *agentpbv2.EnableBuiltinDriverRequest, stream grpc.ServerStreamingServer[agentpbv2.DriverApplyResponse]) error {
	if !s.beginDriverChange() {
		return sendDriverFailure(stream, "OS update in progress")
	}
	defer s.ota.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	name := req.GetName()
	if err := validateDriverName(name); err != nil {
		return sendDriverFailure(stream, err.Error())
	}
	b, ok := s.findBuiltin(name)
	if !ok {
		return sendDriverFailure(stream, fmt.Sprintf("driver %q has no built-in copy", name))
	}
	wasDisabled := s.builtinDisabled(name)
	// Read before the snapshot stashes the /data copy and its conf, and before
	// the apply modprobes the bundled modules (see finalize).
	shadowed := s.shadowedByData(name)
	declared := s.listedModules(name)
	resident := s.residentModules(modulesUnion(declared, imageModules(b.rawPath, name)))

	sendDriverProgress(stream, "enabling", 30)
	snap, err := s.snapshotDriverAllKernels(name)
	if err != nil {
		return sendDriverFailure(stream, err.Error())
	}
	if err := s.setBuiltinDisabled(name, false); err != nil {
		snap.restore()
		s.restoreBuiltinMarker(name, wasDisabled) // the write may have half-applied
		return sendDriverFailure(stream, err.Error())
	}

	ctx := stream.Context()
	rollback := func(err error) error {
		snap.restore()
		s.restoreBuiltinMarker(name, wasDisabled)
		s.reapply(ctx)
		return sendDriverFailure(stream, fmt.Sprintf("apply failed: %v", err))
	}
	commit := func() {
		snap.commit()
		if snap.installed() {
			sendDriverProgress(stream, "removed the /data copy", 90)
		}
	}

	if s.pciPresent(b.pci) {
		// The bundled copy already runs and only copies for other kernels went: an
		// apply would reload the Wi-Fi stack and drop the operator's link.
		if !wasDisabled && !shadowed && s.builtinActive(b, moduleSet(s.loadedModules())) {
			commit()
			sendDriverProgress(stream, "already active", 100)
			return sendDriverCompleted(stream, name, false)
		}
		previousGeneration := s.activationGeneration(name)
		sendDriverProgress(stream, "applying", 70)
		if err := s.apply(ctx, name); err != nil {
			return rollback(err)
		}
		commit()
		return sendDriverCompleted(stream, name, s.rebootNeeded(name, s.stillResident(name, resident, previousGeneration)))
	}

	// Without a card the bundled copy is never merged, so only a removed /data
	// copy needs the merged set refreshed.
	if shadowed {
		sendDriverProgress(stream, "applying", 70)
		if err := s.apply(ctx, ""); err != nil {
			// Same rule as RemoveDriver: a broken neighbour does not undo a settled change.
			if errors.Is(err, context.DeadlineExceeded) || !s.removalSettled(ctx, name) {
				return rollback(err)
			}
			s.logger.Warn("driver add-on enabled, but another add-on failed to apply",
				zap.String("name", name), zap.Error(err))
		}
	}
	commit()
	sendDriverProgress(stream, "enabled; no card present", 100)
	// As in RemoveDriver: the unmerged /data copy's modules are never unloaded.
	var stuck []string
	if shadowed {
		stuck = s.residentModules(declared)
	}
	return sendDriverCompleted(stream, name, s.rebootNeeded(name, stuck))
}

// rebootNeeded logs the modules an enable left loaded and reports whether any
// were: they keep running the code they were loaded with until a reboot.
func (s *DriverService) rebootNeeded(name string, stuck []string) bool {
	if len(stuck) == 0 {
		return false
	}
	s.logger.Info("bundled driver add-on enabled but a reboot is needed to reload its modules",
		zap.String("name", name), zap.Strings("resident_modules", stuck))
	return true
}
