package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/shared/releaseregistry"
)

// newSlotStagingBudget bounds staging after an install. The slot is already
// written and the reboot follows regardless, so a stalled registry must not
// hold it back.
const newSlotStagingBudget = 5 * time.Minute

// maxRegistryManifestSize caps a fetched release manifest.
const maxRegistryManifestSize = 8 << 20

// newSlotStatusTimeout covers `wendyos-update status`, which mounts the
// inactive slot to read its kernel.
const newSlotStatusTimeout = 30 * time.Second

// prArtifactRoot matches the bucket prefix a pull request's images live under.
var prArtifactRoot = regexp.MustCompile(`^pr/[0-9]+/`)

// Release manifest fields the agent reads. The CLI and the publisher own the
// full schema; unknown fields are ignored.
type registryMaster struct {
	Devices map[string]struct {
		ManifestPath string `json:"manifest_path"`
	} `json:"devices"`
}

type registryDevice struct {
	Versions map[string]registryVersion `json:"versions"`
}

type registryVersion struct {
	OTAUpdatePath     string              `json:"ota_update_path"`
	NVMEOTAUpdatePath string              `json:"nvme_ota_update_path"`
	Extensions        []registryExtension `json:"extensions"`
	BuiltinDrivers    []string            `json:"builtin_drivers,omitempty"`
}

type registryExtension struct {
	Name          string   `json:"name"`
	Version       string   `json:"version,omitempty"`
	KernelVersion string   `json:"kernel_version"`
	Path          string   `json:"path"`
	SHA256        string   `json:"sha256"`
	Signature     string   `json:"signature,omitempty"`
	ModulesLoad   []string `json:"modules_load,omitempty"`
}

// DriverSlotStager stages driver add-on rebuilds for the slot an OS update just
// wrote. *DriverService implements it.
type DriverSlotStager interface {
	StageForNewSlot(ctx context.Context, artifactURL string, report func(string))
}

// stageDriversForNewSlot runs between the install and Completed, so every
// client sees the outcome. It is detached from the client: once the slot is
// written, the update stands whether or not the client stays.
func stageDriversForNewSlot(d DriverSlotStager, artifactURL string, sendProgress func(string, int32)) {
	if d == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), newSlotStagingBudget)
	defer cancel()
	d.StageForNewSlot(ctx, artifactURL, func(line string) { sendProgress(line, 100) })
}

// StageForNewSlot puts each installed add-on's rebuild in place for the kernel
// of the slot an OS update just wrote, so it merges on the first boot of that
// slot whichever client started the update. A bundled copy in use is covered
// too unless the new image bundles it as well. Best effort: every add-on that
// will be missing is reported, and nothing here fails the update.
func (s *DriverService) StageForNewSlot(ctx context.Context, artifactURL string, report func(string)) {
	// The client may be gone, so the journal is the only lasting record.
	fail := func(msg string, name string) {
		s.logger.Warn(msg, zap.String("name", name))
		report(msg)
	}
	names, err := s.addonsPinningAKernel()
	if err != nil {
		fail(fmt.Sprintf("driver add-ons not staged: %v", err), "")
		return
	}
	builtins := s.inUseBuiltins()
	if len(names)+len(builtins) == 0 || s.newSlotKernel == nil {
		return
	}
	artifactPath := releaseregistry.ArtifactPath(s.registryOrigin, artifactURL)
	if len(names) == 0 && artifactPath == "" {
		for _, name := range builtins {
			s.logger.Warn("bundled driver add-on not staged: the update is not from the release registry", zap.String("name", name))
		}
		return
	}

	var dm *registryDevice
	var dmErr error
	if len(names) == 0 && artifactPath != "" {
		// Read before the probe, which mounts the inactive slot: usually the new
		// image bundles every copy in use and nothing needs staging.
		dm, dmErr = s.fetchRegistryDevice(ctx, artifactPath)
		if dmErr == nil {
			builtins = slices.DeleteFunc(builtins, func(name string) bool { return targetBundles(dm, artifactPath, name) })
			if len(builtins) == 0 {
				return
			}
		}
	}
	target, err := s.newSlotKernel(ctx)
	if err == nil {
		err = validateKernelDir(target)
	}
	if err != nil {
		fail(fmt.Sprintf("driver add-ons not staged: the new slot's kernel is unknown: %v", err), "")
		return
	}
	if target == s.unameR() {
		// The store carries over, so only a bundled copy can go missing; one in
		// use has no /data copy that loads on this kernel (shadowedByData).
		// The stand-in goes into this bucket and shadows the bundled copy right away
		// (overridden, not active until the reboot; any apply before it links the stand-in).
		names = nil
	}
	bundled := map[string]bool{}
	for _, name := range builtins {
		if !slices.Contains(names, name) { // a /data copy is the operator's pick and always staged
			bundled[name] = true
			names = append(names, name)
		}
	}

	announced, staged := false, false
	// Deferred for a bundled copy: usually the new image ships it too, and then
	// there is nothing to announce.
	announce := func() {
		if !announced {
			announced = true
			report(fmt.Sprintf("staging driver add-ons for kernel %s", target))
		}
	}
	defer func() {
		// Only now: pruning per add-on could drop another one's only copy first.
		if staged {
			s.mu.Lock()
			s.pruneStore(target)
			s.mu.Unlock()
		}
	}()
	for _, name := range names {
		if fileExists(s.rawPath(target, name)) {
			continue // staged before the install, e.g. by `wendy os update`
		}
		if artifactPath == "" {
			// Nothing names the release, and the device may be offline.
			msg := fmt.Sprintf("driver add-on %s not staged for kernel %s: the update is not from the release registry", name, target)
			if bundled[name] {
				// A local build likely bundles it too; old clients would show a loss.
				s.logger.Warn(msg, zap.String("name", name))
				continue
			}
			fail(msg, name)
			continue
		}
		if !bundled[name] {
			announce()
		}
		if dm == nil && dmErr == nil {
			dm, dmErr = s.fetchRegistryDevice(ctx, artifactPath)
		}
		if dmErr != nil {
			fail(fmt.Sprintf("driver add-on %s not staged for kernel %s: %v", name, target, dmErr), name)
			continue
		}
		if bundled[name] {
			if targetBundles(dm, artifactPath, name) {
				continue // the new image brings its own copy
			}
			announce()
		}
		e, n := pickRebuild(dm, name, target, artifactPath)
		if n == 0 && targetBundles(dm, artifactPath, name) {
			// Same wording as the CLI pre-flight: nothing is lost.
			msg := fmt.Sprintf("driver add-on %s: no rebuild published; the image's bundled copy will be used", name)
			s.logger.Info(msg, zap.String("name", name))
			report(msg)
			continue
		}
		if n != 1 {
			reason := "no rebuild published for kernel " + target
			switch {
			case n > 1:
				reason = fmt.Sprintf("the manifest has %d rebuilds for kernel %s", n, target)
			case !releaseListed(dm, artifactPath):
				reason = "the update is not listed in the release manifest"
			}
			fail(fmt.Sprintf("driver add-on %s not staged for kernel %s: %s", name, target, reason), name)
			continue
		}
		if err := s.stageRebuild(ctx, e, bundled[name]); err != nil {
			fail(fmt.Sprintf("driver add-on %s not staged for kernel %s: %v", name, target, err), name)
			continue
		}
		staged = true
		report(fmt.Sprintf("staged driver add-on %s for kernel %s", name, target))
	}
}

// addonsPinningAKernel names the installed add-ons a kernel change can strand:
// those built for one kernel, and unreadable ones, whose kernel nobody knows.
func (s *DriverService) addonsPinningAKernel() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copies, err := s.installedCopies()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range copies {
		if kernel, readable := imageKernel(c.rawPath, c.name); kernel != "" || !readable {
			names = append(names, c.name)
		}
	}
	return names, nil
}

// stageRebuild places e for its kernel; builtin marks a rebuild standing in for
// a bundled copy rather than a /data one.
func (s *DriverService) stageRebuild(ctx context.Context, e registryExtension, builtin bool) error {
	if e.Path == "" {
		return errors.New("the published rebuild has no artifact path")
	}
	sig, err := base64.StdEncoding.DecodeString(e.Signature)
	if err != nil {
		return errors.New("the published rebuild has an unreadable signature")
	}
	return s.InstallFromURL(ctx, DriverInstallSpec{
		Name:                 e.Name,
		KernelVersion:        e.KernelVersion,
		SHA256:               e.SHA256,
		Signature:            sig,
		ArtifactURL:          s.registryOrigin + "/" + e.Path,
		ModulesLoad:          e.ModulesLoad,
		StageOnly:            true,
		onlyIfInstalled:      !builtin,
		onlyIfBuiltinEnabled: builtin,
	})
}

// fetchRegistryDevice reads this device's release manifest beside the artifact:
// a pull request publishes its rebuilds only next to its own image.
func (s *DriverService) fetchRegistryDevice(ctx context.Context, artifactPath string) (*registryDevice, error) {
	root := prArtifactRoot.FindString(artifactPath)

	deviceType := ""
	if s.deviceType != nil {
		deviceType = s.deviceType()
	}
	if deviceType == "" {
		return nil, errors.New("the device type is unknown")
	}
	var master registryMaster
	if err := s.fetchManifest(ctx, s.registryOrigin+"/"+root+"manifests/master.json", &master); err != nil {
		return nil, err
	}
	dev, ok := master.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return nil, fmt.Errorf("device type %q is not in the release manifest", deviceType)
	}
	var dm registryDevice
	if err := s.fetchManifest(ctx, s.registryOrigin+"/"+dev.ManifestPath, &dm); err != nil {
		return nil, err
	}
	return &dm, nil
}

func (s *DriverService) fetchManifest(ctx context.Context, url string, v any) error {
	body, err := s.httpGet(ctx, url)
	if err != nil {
		return fmt.Errorf("reading the release manifest: %w", err)
	}
	defer body.Close()
	b, err := io.ReadAll(io.LimitReader(body, maxRegistryManifestSize+1))
	if err != nil {
		return fmt.Errorf("reading the release manifest: %w", err)
	}
	if len(b) > maxRegistryManifestSize {
		return errors.New("the release manifest is too large")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("the release manifest is unreadable: %w", err)
	}
	return nil
}

// pickRebuild finds the published rebuild of name for kernel in the release that
// published the artifact, and how many matched: only exactly one is an answer.
// No stand-in from another release: only the artifact's own release says which
// build of the add-on goes with it.
func pickRebuild(dm *registryDevice, name, kernel, artifactPath string) (registryExtension, int) {
	var match registryExtension
	n := 0
	for _, v := range dm.Versions {
		if !publishes(v, artifactPath) {
			continue
		}
		for _, e := range v.Extensions {
			if e.Name == name && e.KernelVersion == kernel {
				match = e
				n++
			}
		}
	}
	return match, n
}

// targetBundles reports whether the release that published the artifact ships
// name inside its image. Releases from before bundling carry no list.
func targetBundles(dm *registryDevice, artifactPath, name string) bool {
	for _, v := range dm.Versions {
		if publishes(v, artifactPath) && slices.Contains(v.BuiltinDrivers, name) {
			return true
		}
	}
	return false
}

// releaseListed reports whether any version in the manifest publishes the artifact.
func releaseListed(dm *registryDevice, artifactPath string) bool {
	for _, v := range dm.Versions {
		if publishes(v, artifactPath) {
			return true
		}
	}
	return false
}

func publishes(v registryVersion, artifactPath string) bool {
	return artifactPath != "" && (v.OTAUpdatePath == artifactPath || v.NVMEOTAUpdatePath == artifactPath)
}

// newSlotKernelFromStatus reads the kernel of the slot an update just wrote out
// of `wendyos-update status --json`: the pending update's target, or else the
// slot that is not booted.
func newSlotKernelFromStatus(out []byte) (string, error) {
	var st wendyOSEngineStatus
	if err := json.Unmarshal(out, &st); err != nil {
		return "", fmt.Errorf("unreadable updater status: %w", err)
	}
	for _, slot := range st.Slots {
		if st.Pending != nil && slot.Slot != slotName(st.Pending.TargetSlot) {
			continue
		}
		if slot.Booted {
			if st.Pending != nil {
				return "", fmt.Errorf("the pending update targets the running slot %s", slot.Slot)
			}
			continue
		}
		if slot.Kernel == "" {
			return "", fmt.Errorf("the kernel of slot %s could not be read", slot.Slot)
		}
		return slot.Kernel, nil
	}
	return "", errors.New("the updater reports no slot to boot next")
}

// wendyOSNewSlotKernel asks wendyos-update for the new slot's kernel.
func wendyOSNewSlotKernel(ctx context.Context) (string, error) {
	binary, found := resolveWendyOSBinary()
	if !found {
		return "", errors.New("wendyos-update is not installed")
	}
	ctx, cancel := context.WithTimeout(ctx, newSlotStatusTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "status", "--json")
	cmd.Env = envWithPath(driverSystemPath)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("wendyos-update status: %w", err)
	}
	return newSlotKernelFromStatus(out)
}

// readDeviceType returns the board id the release manifest is keyed by.
func readDeviceType() string {
	data, err := os.ReadFile(deviceTypePath)
	if err != nil {
		return ""
	}
	deviceType, _ := parseDeviceType(string(data))
	return deviceType
}
