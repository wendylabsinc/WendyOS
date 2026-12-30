package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// maxRegistryManifestSize caps a fetched release manifest.
const maxRegistryManifestSize = 8 << 20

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
	BuiltinDrivers    []string            `json:"builtin_drivers,omitempty"`
	OTAUpdatePath     string              `json:"ota_update_path"`
	NVMEOTAUpdatePath string              `json:"nvme_ota_update_path"`
	Extensions        []registryExtension `json:"extensions"`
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

// readDeviceType returns the board id the release manifest is keyed by.
func readDeviceType() string {
	data, err := os.ReadFile(deviceTypePath)
	if err != nil {
		return ""
	}
	deviceType, _ := parseDeviceType(string(data))
	return deviceType
}
