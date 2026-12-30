package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/osimage"
	"golang.org/x/sync/errgroup"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/releaseregistry"
)

// driverExtensionsForChannel resolves the device's OS version by default, the
// latest nightly with nightly=true, or a PR's own version ("pr-<N>"). Callers
// still filter by the device's kernel, and the agent verifies the image before
// applying it.
func driverExtensionsForChannel(ctx context.Context, deviceType, osVersion string, nightly bool, pr int) ([]extensionEntry, error) {
	v, err := deviceVersionFor(ctx, deviceType, osVersion, nightly, pr)
	if err != nil {
		return nil, err
	}
	return v.Extensions, nil
}

// deviceVersionFor resolves the manifest entry the same way for every reader.
func deviceVersionFor(ctx context.Context, deviceType, osVersion string, nightly bool, pr int) (deviceVersion, error) {
	if nightly && pr > 0 {
		return deviceVersion{}, fmt.Errorf("--nightly and --pr cannot be combined")
	}
	var main *mainManifest
	var err error
	if pr > 0 {
		main, err = osimage.FetchPRCatalog(ctx, pr)
	} else {
		main, err = osimage.FetchCatalog(ctx)
	}
	if err != nil {
		return deviceVersion{}, err
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return deviceVersion{}, fmt.Errorf("device type %q not found in the manifest", deviceType)
	}
	version := osVersion
	switch {
	case pr > 0:
		version = osimage.PRVersion(dev)
	case nightly:
		version = dev.LatestNightly
		if version == "" {
			return deviceVersion{}, fmt.Errorf("no nightly version available for %s", deviceType)
		}
	}
	dm, err := osimage.FetchManifest(ctx, dev.ManifestPath)
	if err != nil {
		return deviceVersion{}, err
	}
	v, ok := dm.Versions[version]
	if !ok {
		return deviceVersion{}, fmt.Errorf("no manifest entry for version %s on %s", version, deviceType)
	}
	return v, nil
}

// targetReleaseEntry reads the entry an OS update installs, by its exact version
// (or a PR's). A release that predates builtin_drivers bundles nothing.
func targetReleaseEntry(ctx context.Context, deviceType, osVersion string, pr int) (deviceVersion, error) {
	return deviceVersionFor(ctx, deviceType, osVersion, false, pr)
}

// prArtifactPath matches the bucket prefix a pull request's images live under.
var prArtifactPath = regexp.MustCompile(`^pr/([0-9]+)/`)

// artifactRelease names the published release an OTA artifact URL belongs to,
// and its pull request when it is one's. Both are zero for an artifact outside
// the registry or not listed in it; err says why the manifest could not be read.
func artifactRelease(ctx context.Context, deviceType, artifactURL string) (version string, pr int, err error) {
	path := releaseregistry.ArtifactPath(gcsBaseURL, artifactURL)
	if path == "" || deviceType == "" {
		return "", 0, nil
	}
	var main *mainManifest
	if m := prArtifactPath.FindStringSubmatch(path); m != nil {
		if pr, err = strconv.Atoi(m[1]); err != nil {
			return "", 0, nil
		}
		main, err = osimage.FetchPRCatalog(ctx, pr)
	} else {
		main, err = osimage.FetchCatalog(ctx)
	}
	if err != nil {
		return "", 0, err
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return "", 0, nil
	}
	dm, err := osimage.FetchManifest(ctx, dev.ManifestPath)
	if err != nil {
		return "", 0, err
	}
	versions := make([]string, 0, len(dm.Versions))
	for v := range dm.Versions {
		versions = append(versions, v)
	}
	sort.Strings(versions)
	for _, v := range versions {
		if entry := dm.Versions[v]; v != "" && (entry.OTAUpdatePath == path || entry.NVMEOTAUpdatePath == path) {
			return v, pr, nil
		}
	}
	return "", 0, nil
}

// releaseOfArtifact is artifactRelease for the driver pre-flight: it warns
// when the lookup failed, since the pre-flight then reports only that the
// target is unknown.
func releaseOfArtifact(ctx context.Context, deviceType, artifactURL string) (string, int) {
	version, pr, err := artifactRelease(ctx, deviceType, artifactURL)
	if err != nil {
		cliLogln("%s", tui.WarningMessage("Could not look up the artifact in the release manifest: "+err.Error()))
	}
	return version, pr
}

// deviceInfo is the aggregated info shown in the picker for one device.
type deviceInfo struct {
	Key            string // manifest key, e.g. "raspberry-pi-5"
	Name           string // human-readable name
	LatestVersion  string // latest stable version tag
	NightlyVersion string // latest prerelease version tag
	Stability      string // "stable" or "experimental"
	ManifestPath   string // where the device's own manifest is published
	// Manifest is nil until loadManifest reads it: a device list is built from
	// the master manifest alone.
	Manifest *deviceManifest
}

// getAvailableDevices lists the devices of the release master manifest. It
// reads no device's own manifest; see deviceInfos.
func getAvailableDevices(ctx context.Context) ([]deviceInfo, error) {
	main, err := osimage.FetchCatalog(ctx)
	if err != nil {
		return nil, err
	}

	devices := deviceInfos(main, func(dev manifestDevice) string { return dev.Latest })

	// Stable devices first, then alphabetically within each group.
	sort.Slice(devices, func(i, j int) bool {
		si := devices[i].Stability == "stable"
		sj := devices[j].Stability == "stable"
		if si != sj {
			return si
		}
		return devices[i].Name < devices[j].Name
	})

	return devices, nil
}

// deviceInfos returns a deviceInfo for every device in main that publishes a
// manifest, in no particular order. latest picks the version reported as the
// device's latest. Everything a device list shows is in the master manifest, so
// no device's own manifest is read here: reading all of them first kept the
// device picker closed for seconds, and for minutes on a slow network. The
// manifest of the device that gets chosen is read with loadManifest.
func deviceInfos(main *mainManifest, latest func(manifestDevice) string) []deviceInfo {
	var devices []deviceInfo
	for key, dev := range main.Devices {
		// Every caller lists devices to pick from; an alias would duplicate its device.
		if dev.ManifestPath == "" || dev.AliasOf != "" {
			continue
		}
		devices = append(devices, deviceInfo{
			Key:            key,
			Name:           humanizeDeviceKey(key),
			LatestVersion:  latest(dev),
			NightlyVersion: dev.LatestNightly,
			Stability:      dev.Stability,
			ManifestPath:   dev.ManifestPath,
		})
	}
	return devices
}

// loadManifest reads the device's own manifest unless it is already loaded. It
// returns the cause as is; deviceManifestError words it for someone who named
// the device on the command line.
func (d *deviceInfo) loadManifest(ctx context.Context) error {
	if d.Manifest != nil {
		return nil
	}
	dm, err := osimage.FetchManifest(ctx, d.ManifestPath)
	if err != nil {
		return err
	}
	d.Manifest = dm
	return nil
}

// deviceManifestError reports a device whose own manifest could not be read.
// It keeps the cause, so a network failure is not mistaken for a device that
// was never published.
func deviceManifestError(name string, cause error) error {
	return fmt.Errorf("could not load the WendyOS versions for %s: %w; check your network connection and try again", name, cause)
}

// deviceManifestFetchLimit caps how many device manifests loadDeviceManifests
// downloads at once.
const deviceManifestFetchLimit = 8

// loadDeviceManifests reads the manifest of every device in devices, for a
// caller that needs them all before it lists anything. The downloads run in
// parallel: fetched one after another they took seconds, and minutes on a slow
// network. A device whose manifest can't be fetched keeps a nil Manifest.
func loadDeviceManifests(devices []deviceInfo, fetch func(path string) (*deviceManifest, error)) {
	var g errgroup.Group
	g.SetLimit(deviceManifestFetchLimit)
	for i := range devices {
		g.Go(func() error {
			if dm, err := fetch(devices[i].ManifestPath); err == nil {
				devices[i].Manifest = dm
			}
			return nil
		})
	}
	_ = g.Wait()
}

// getAvailablePRDevices mirrors getAvailableDevices for a per-PR manifest.
// The master entries' ManifestPath values are already "pr/<N>/manifests/<device>.json"
// (written by the publish-pr job), so loadManifest works unchanged.
func getAvailablePRDevices(ctx context.Context, pr int) ([]deviceInfo, error) {
	main, err := osimage.FetchPRCatalog(ctx, pr)
	if err != nil {
		return nil, err
	}

	devices := deviceInfos(main, osimage.PRVersion)

	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })

	return devices, nil
}

// thorDeviceType is the manifest key / --device-type for the AGX Thor.
const thorDeviceType = "jetson-agx-thor"

// orinDeviceType is the manifest key / --device-type for the AGX Orin. Unlike
// Thor it supports two install modes: the NVMe disk image (regular drive
// flow) and the onboard-eMMC USB-recovery flash (--storage emmc).
const orinDeviceType = "jetson-agx-orin"

const orinNanoDeviceType = "jetson-orin-nano"

func isT234RecoveryDevice(deviceType string) bool {
	return deviceType == orinDeviceType || deviceType == orinNanoDeviceType
}

// fetchInstallMainManifest is the master manifest that install aliases are
// read from; tests replace it so commands that never reach a manifest stay offline.
var fetchInstallMainManifest = func(ctx context.Context, pr int) (*mainManifest, error) {
	if pr > 0 {
		return osimage.FetchPRCatalog(ctx, pr)
	}
	return osimage.FetchCatalog(ctx)
}

// resolveInstallDeviceType maps a device type that the manifest marks as an
// alias to the device and storage it stands for.
func resolveInstallDeviceType(ctx context.Context, deviceType, storage string, pr int) (string, string, error) {
	if deviceType == "" {
		return deviceType, storage, nil
	}
	main, err := fetchInstallMainManifest(ctx, pr)
	if err != nil {
		// No alias is known without the manifest; the steps that need it report the failure.
		return deviceType, storage, nil
	}
	return osimage.ResolveAlias(main, deviceType, storage)
}

// thorFlashpackInfo is the resolved flashpack download for a Thor version.
type thorFlashpackInfo struct {
	URL       string
	Checksum  string
	SizeBytes int64
	Version   string
}

// getThorFlashpackInfo resolves the USB-recovery flashpack for a Thor version.
func getThorFlashpackInfo(version string, nightly bool, pr int) (*thorFlashpackInfo, error) {
	dm, version, err := resolveDeviceArtifact(thorDeviceType, version, nightly, pr)
	if err != nil {
		return nil, err
	}
	v, ok := dm.Versions[version]
	if !ok {
		return nil, fmt.Errorf("version %s not found for %s", version, thorDeviceType)
	}
	if v.FlashpackPath == "" {
		return nil, fmt.Errorf("version %s has no flashpack artifact in the manifest", version)
	}
	return &thorFlashpackInfo{
		URL:       gcsBaseURL + "/" + v.FlashpackPath,
		Checksum:  v.FlashpackChecksum,
		SizeBytes: v.FlashpackSizeBytes,
		Version:   version,
	}, nil
}

// dragonwingBundleInfo is the resolved qcomflash bundle download for a version.
type dragonwingBundleInfo struct {
	URL       string
	Checksum  string
	SizeBytes int64
	Version   string
}

func getDragonwingBundleInfo(board dragonwingBoard, version string, nightly bool, pr int) (*dragonwingBundleInfo, error) {
	dm, version, err := resolveDeviceArtifact(board.deviceType, version, nightly, pr)
	if err != nil {
		return nil, err
	}
	return dragonwingBundleFrom(dm, board, version)
}

// dragonwingBundleFrom picks the bundle for version out of a fetched manifest,
// split from the fetch so the selection is testable.
func dragonwingBundleFrom(dm *deviceManifest, board dragonwingBoard, version string) (*dragonwingBundleInfo, error) {
	v, ok := dm.Versions[version]
	if !ok {
		return nil, fmt.Errorf("version %s not found for %s", version, board.deviceType)
	}
	path, sum, size := v.QcomflashPath, v.QcomflashChecksum, v.QcomflashSizeBytes
	var missing []string
	if path == "" {
		missing = append(missing, "qcomflash_path")
	}
	if sum == "" {
		missing = append(missing, "qcomflash_checksum")
	}
	if size <= 0 {
		missing = append(missing, "qcomflash_size_bytes")
	}
	switch len(missing) {
	case 0:
	case 3:
		// No dedicated triple at all: an IQ-8275 bundle is also published
		// under the generic image fields.
		path, sum, size = v.Path, v.Checksum, v.SizeBytes
	default:
		// Falling back from a half-published triple would fetch a different
		// artifact, and a size of zero skips the disk-space pre-flight the
		// ~23x extraction depends on.
		return nil, fmt.Errorf("version %s publishes an incomplete flash bundle: %s missing from the manifest",
			version, strings.Join(missing, ", "))
	}
	// The generic fallback is held to the dedicated triple's bar: a size of zero
	// skips the disk-space pre-flight, and the extraction then dies with ENOSPC
	// part way through instead of refusing before the download.
	var unusable []string
	if path == "" {
		unusable = append(unusable, "path")
	}
	if size <= 0 {
		unusable = append(unusable, "size_bytes")
	}
	if len(unusable) > 0 {
		return nil, fmt.Errorf("version %s has no usable flash bundle in the manifest: %s missing",
			version, strings.Join(unusable, ", "))
	}
	return &dragonwingBundleInfo{
		URL:       gcsBaseURL + "/" + path,
		Checksum:  sum,
		SizeBytes: size,
		Version:   version,
	}, nil
}

// firmwareManifest contains version info for a specific chip.
type firmwareManifest struct {
	ChipID     string                         `json:"chip_id"`
	FirmwareID string                         `json:"firmware_id"`
	Versions   map[string]firmwareVersionInfo `json:"versions"`
}

// firmwareVersionInfo describes one firmware version.
type firmwareVersionInfo struct {
	Path      string             `json:"path"`
	SizeBytes int64              `json:"size_bytes"`
	Checksum  string             `json:"checksum"`
	IsLatest  bool               `json:"is_latest"`
	IsNightly bool               `json:"is_nightly"`
	Companion *firmwareCompanion `json:"companion,omitempty"`
}

type firmwareCompanion struct {
	BuildID   string `json:"build_id"`
	Path      string `json:"path"`
	Checksum  string `json:"checksum"`
	SizeBytes int64  `json:"size_bytes"`
}

func fetchFirmwareManifest(path string) (*firmwareManifest, error) {
	return fetchFirmwareManifestContext(context.Background(), path)
}

func fetchFirmwareManifestContext(ctx context.Context, path string) (*firmwareManifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	url := gcsBaseURL + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching firmware manifest: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("firmware manifest returned status %d", resp.StatusCode)
	}

	var fm firmwareManifest
	if err := json.NewDecoder(resp.Body).Decode(&fm); err != nil {
		return nil, fmt.Errorf("decoding firmware manifest: %w", err)
	}
	return &fm, nil
}

func getFirmwareInfo(fm *firmwareManifest, ver string) (*imageInfo, error) {
	v, ok := fm.Versions[ver]
	if !ok {
		return nil, fmt.Errorf("version %s not found in firmware manifest", ver)
	}

	return &imageInfo{
		DownloadURL: gcsBaseURL + "/" + v.Path,
		ImageSize:   v.SizeBytes,
		Checksum:    v.Checksum,
		Version:     ver,
	}, nil
}

// humanizeDeviceKey converts a manifest key like "raspberry-pi-5" to "Raspberry Pi 5".
func humanizeDeviceKey(key string) string {
	words := strings.Split(key, "-")
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func fetchMainManifest() (*mainManifest, error) {
	return osimage.FetchCatalog(context.Background())
}

func fetchDeviceManifest(path string) (*deviceManifest, error) {
	return osimage.FetchManifest(context.Background(), path)
}

func fetchPRMainManifest(pr int) (*mainManifest, error) {
	return osimage.FetchPRCatalog(context.Background(), pr)
}

func resolveDeviceArtifact(deviceType, version string, nightly bool, pr int) (*deviceManifest, string, error) {
	return osimage.ResolveVersion(context.Background(), deviceType, version, nightly, pr)
}

func getLatestOTAInfoForDeviceType(deviceType string, storageMedium string, nightly bool) (artifactURL, latestVersion string, err error) {
	return osimage.LatestOTA(context.Background(), deviceType, storageMedium, nightly)
}

const gcsBaseURL = osimage.BaseURL

var ErrManifestUnreachable = osimage.ErrManifestUnreachable

type mainManifest = osimage.Catalog
type manifestDevice = osimage.Device
type deviceManifest = osimage.Manifest
type deviceVersion = osimage.Version
type extensionEntry = osimage.Extension
type imageInfo = osimage.Image
type recoveryFlashpackInfo = osimage.Flashpack
