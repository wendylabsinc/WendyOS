package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/releaseregistry"
)

const gcsBaseURL = "https://storage.googleapis.com/wendyos-images-public"

// mainManifest is the top-level manifest fetched from GCS master.json.
type mainManifest struct {
	Devices  map[string]manifestDevice `json:"devices"`
	Firmware map[string]manifestDevice `json:"firmware,omitempty"`
}

// manifestDevice describes a single device entry in the main manifest.
type manifestDevice struct {
	Latest        string `json:"latest"`
	LatestNightly string `json:"latest_nightly"`
	ManifestPath  string `json:"manifest_path"`
	Stability     string `json:"stability"`
	// An alias stays listed for units that still report it; it stands for
	// AliasStorage of AliasOf, so pickers offer only AliasOf.
	AliasOf      string `json:"alias_of,omitempty"`
	AliasStorage string `json:"alias_storage,omitempty"`
}

// deviceManifest contains version info for a specific device.
type deviceManifest struct {
	DeviceID string                   `json:"device_id"`
	Versions map[string]deviceVersion `json:"versions"`
}

// deviceVersion describes one OS image version.
type deviceVersion struct {
	InstallMode            string `json:"install_mode"`
	Path                   string `json:"path"`
	SizeBytes              int64  `json:"size_bytes"`
	Checksum               string `json:"checksum"`
	IsLatest               bool   `json:"is_latest"`
	IsNightly              bool   `json:"is_nightly"`
	OTACommit              string `json:"ota_commit"`
	NVMEOTACommit          string `json:"nvme_ota_commit"`
	OTAUpdatePath          string `json:"ota_update_path"`
	OTAUpdateChecksum      string `json:"ota_update_checksum"`
	OTAUpdateSizeBytes     int64  `json:"ota_update_size_bytes"`
	NVMEOTAUpdatePath      string `json:"nvme_ota_update_path"`
	NVMEOTAUpdateChecksum  string `json:"nvme_ota_update_checksum"`
	NVMEOTAUpdateSizeBytes int64  `json:"nvme_ota_update_size_bytes"`
	BmapPath               string `json:"bmap_path"`

	ZstPath      string `json:"zst_path"`
	ZstChecksum  string `json:"zst_checksum"`
	ZstSizeBytes int64  `json:"zst_size_bytes"`

	// Storage-keyed image+bmap+zst triples (NVMe).
	NVMEPath         string `json:"nvme_path"`
	NVMEChecksum     string `json:"nvme_checksum"`
	NVMESizeBytes    int64  `json:"nvme_size_bytes"`
	NVMEBmapPath     string `json:"nvme_bmap_path"`
	NVMEZstPath      string `json:"nvme_zst_path"`
	NVMEZstChecksum  string `json:"nvme_zst_checksum"`
	NVMEZstSizeBytes int64  `json:"nvme_zst_size_bytes"`

	// Storage-keyed image+bmap+zst triples (SD / removable card; the default).
	SDPath         string `json:"sd_path"`
	SDChecksum     string `json:"sd_checksum"`
	SDSizeBytes    int64  `json:"sd_size_bytes"`
	SDBmapPath     string `json:"sd_bmap_path"`
	SDZstPath      string `json:"sd_zst_path"`
	SDZstChecksum  string `json:"sd_zst_checksum"`
	SDZstSizeBytes int64  `json:"sd_zst_size_bytes"`

	// Explicit raw-media artifacts retained for --rootfs-only on recovery-first
	// T234 releases. They deliberately do not fall back to legacy image fields.
	NVMERootfsOnlyPath         string `json:"nvme_rootfs_only_path"`
	NVMERootfsOnlyChecksum     string `json:"nvme_rootfs_only_checksum"`
	NVMERootfsOnlySizeBytes    int64  `json:"nvme_rootfs_only_size_bytes"`
	NVMERootfsOnlyBmapPath     string `json:"nvme_rootfs_only_bmap_path"`
	NVMERootfsOnlyZstPath      string `json:"nvme_rootfs_only_zst_path"`
	NVMERootfsOnlyZstChecksum  string `json:"nvme_rootfs_only_zst_checksum"`
	NVMERootfsOnlyZstSizeBytes int64  `json:"nvme_rootfs_only_zst_size_bytes"`
	SDRootfsOnlyPath           string `json:"sd_rootfs_only_path"`
	SDRootfsOnlyChecksum       string `json:"sd_rootfs_only_checksum"`
	SDRootfsOnlySizeBytes      int64  `json:"sd_rootfs_only_size_bytes"`
	SDRootfsOnlyBmapPath       string `json:"sd_rootfs_only_bmap_path"`
	SDRootfsOnlyZstPath        string `json:"sd_rootfs_only_zst_path"`
	SDRootfsOnlyZstChecksum    string `json:"sd_rootfs_only_zst_checksum"`
	SDRootfsOnlyZstSizeBytes   int64  `json:"sd_rootfs_only_zst_size_bytes"`

	// Thor flashpack: the USB-recovery flash artifact (a .tar.zst) wendy downloads,
	// extracts and flashes. Only present for jetson-agx-thor.
	FlashpackPath      string `json:"flashpack_path"`
	FlashpackChecksum  string `json:"flashpack_checksum"`
	FlashpackSizeBytes int64  `json:"flashpack_size_bytes"`

	NVMEFlashpackPath      string `json:"nvme_flashpack_path"`
	NVMEFlashpackChecksum  string `json:"nvme_flashpack_checksum"`
	NVMEFlashpackSizeBytes int64  `json:"nvme_flashpack_size_bytes"`
	EMMCFlashpackPath      string `json:"emmc_flashpack_path"`
	EMMCFlashpackChecksum  string `json:"emmc_flashpack_checksum"`
	EMMCFlashpackSizeBytes int64  `json:"emmc_flashpack_size_bytes"`

	// Dragonwing EDL bundle; newer boards publish only here so older CLIs
	// fail resolution instead of silently downloading the wrong artifact.
	QcomflashPath      string `json:"qcomflash_path"`
	QcomflashChecksum  string `json:"qcomflash_checksum"`
	QcomflashSizeBytes int64  `json:"qcomflash_size_bytes"`

	// Driver add-ons (systemd-sysext .raw) published for this OS version, one per
	// (name, kernel). Written by the publisher's --extension-file; the CLI resolves
	// install-by-name against these. Mirrors the publisher's ExtensionMetadata.
	Extensions     []extensionEntry `json:"extensions,omitempty"`
	BuiltinDrivers []string         `json:"builtin_drivers,omitempty"`
	Devkit         *struct {
		KernelVersion string `json:"kernel_version"`
	} `json:"devkit,omitempty"`
}

// extensionEntry is one driver add-on in a version's extensions[]. The fields
// mirror the publisher's ExtensionMetadata and map onto the agent's DriverSpec.
type extensionEntry struct {
	Name          string   `json:"name"`
	Version       string   `json:"version,omitempty"`
	KernelVersion string   `json:"kernel_version"`
	Path          string   `json:"path"`
	SHA256        string   `json:"sha256"`
	SizeBytes     int64    `json:"size_bytes"`
	Signature     string   `json:"signature,omitempty"`
	ModulesLoad   []string `json:"modules_load,omitempty"`
}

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
		main, err = fetchPRMainManifestContext(ctx, pr)
	} else {
		main, err = fetchMainManifestContext(ctx)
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
		version = prDeviceVersion(dev)
	case nightly:
		version = dev.LatestNightly
		if version == "" {
			return deviceVersion{}, fmt.Errorf("no nightly version available for %s", deviceType)
		}
	}
	dm, err := fetchDeviceManifestContext(ctx, dev.ManifestPath)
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
		main, err = fetchPRMainManifestContext(ctx, pr)
	} else {
		main, err = fetchMainManifestContext(ctx)
	}
	if err != nil {
		return "", 0, err
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return "", 0, nil
	}
	dm, err := fetchDeviceManifestContext(ctx, dev.ManifestPath)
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

// imageInfo describes a downloadable OS image.
type imageInfo struct {
	DownloadURL string
	Checksum    string
	ImageSize   int64
	Version     string
	BmapURL     string
	ZstURL      string
	ZstChecksum string
	// Storage is the resolved manifest variant ("sd"/"nvme"/""), used to keep
	// the on-disk cache keyed per variant so an SD download and an NVMe download
	// of the same device+version never collide on one cache file.
	Storage string
}

func fetchMainManifest() (*mainManifest, error) {
	return fetchMainManifestContext(context.Background())
}

// mainManifestMemo keeps the master manifests one command has downloaded, by
// URL, so that its steps (alias lookup, driver pinning, the device list) share
// one download.
type mainManifestMemo struct {
	mu    sync.Mutex
	byURL map[string]*mainManifest
}

type mainManifestMemoKey struct{}

// withMainManifestMemo returns a context under which each master manifest is
// downloaded at most once. A failed download is not kept, so the next step that
// needs the manifest tries again. The manifest is shared: do not modify it.
func withMainManifestMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(mainManifestMemoKey{}).(*mainManifestMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, mainManifestMemoKey{}, &mainManifestMemo{byURL: make(map[string]*mainManifest)})
}

// memoizedMainManifest returns the master manifest at url, downloading it with
// download unless ctx's memo already holds it.
func memoizedMainManifest(ctx context.Context, url string, download func() (*mainManifest, error)) (*mainManifest, error) {
	memo, ok := ctx.Value(mainManifestMemoKey{}).(*mainManifestMemo)
	if !ok {
		return download()
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if m, ok := memo.byURL[url]; ok {
		return m, nil
	}
	m, err := download()
	if err != nil {
		return nil, err
	}
	memo.byURL[url] = m
	return m, nil
}

func fetchMainManifestContext(ctx context.Context) (*mainManifest, error) {
	return memoizedMainManifest(ctx, gcsBaseURL+"/manifests/master.json", func() (*mainManifest, error) {
		return downloadMainManifest(ctx)
	})
}

func downloadMainManifest(ctx context.Context) (*mainManifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gcsBaseURL+"/manifests/master.json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching main manifest: %w: %w", ErrManifestUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: manifest returned status %d", ErrManifestUnreachable, resp.StatusCode)
	}

	var m mainManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding main manifest: %w", err)
	}
	return &m, nil
}

func fetchDeviceManifest(path string) (*deviceManifest, error) {
	return fetchDeviceManifestContext(context.Background(), path)
}

func fetchDeviceManifestContext(ctx context.Context, path string) (*deviceManifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	url := gcsBaseURL + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching device manifest: %w: %w", ErrManifestUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: device manifest returned status %d", ErrManifestUnreachable, resp.StatusCode)
	}

	var dm deviceManifest
	if err := json.NewDecoder(resp.Body).Decode(&dm); err != nil {
		return nil, fmt.Errorf("decoding device manifest: %w", err)
	}
	return &dm, nil
}

// getAvailableDevices lists the devices of the release master manifest. It
// reads no device's own manifest; see deviceInfos.
func getAvailableDevices(ctx context.Context) ([]deviceInfo, error) {
	main, err := fetchMainManifestContext(ctx)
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
	dm, err := fetchDeviceManifestContext(ctx, d.ManifestPath)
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

// prBasePath returns the GCS path prefix under which a PR build's manifests
// and images are published, e.g. "pr/123/".
func prBasePath(pr int) string {
	return fmt.Sprintf("pr/%d/", pr)
}

// fetchPRMainManifest fetches the per-PR master manifest written by the
// wendyos-builder publish-pr job.
func fetchPRMainManifest(pr int) (*mainManifest, error) {
	return fetchPRMainManifestContext(context.Background(), pr)
}

func fetchPRMainManifestContext(ctx context.Context, pr int) (*mainManifest, error) {
	url := gcsBaseURL + "/" + prBasePath(pr) + "manifests/master.json"
	return memoizedMainManifest(ctx, url, func() (*mainManifest, error) {
		return downloadPRMainManifest(ctx, pr, url)
	})
}

func downloadPRMainManifest(ctx context.Context, pr int, url string) (*mainManifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching PR %d manifest: %w: %w", pr, ErrManifestUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("no build found for PR %d — is the build still running or the PR closed?", pr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: PR %d manifest returned status %d", ErrManifestUnreachable, pr, resp.StatusCode)
	}

	var m mainManifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding PR %d manifest: %w", pr, err)
	}
	return &m, nil
}

// prDeviceVersion resolves the version tag to install/update for a PR device
// entry: the PR's Latest version, falling back to LatestNightly when the PR
// only published a nightly-style build. The publish-pr job always writes with
// --nightly, so Latest is empty and LatestNightly carries the "pr-N" tag —
// every PR device entry hits the fallback in practice. Shared by
// getAvailablePRDevices and getPROTAInfoForDeviceType so the two stay
// consistent.
func prDeviceVersion(dev manifestDevice) string {
	if dev.Latest != "" {
		return dev.Latest
	}
	return dev.LatestNightly
}

// getAvailablePRDevices mirrors getAvailableDevices for a per-PR manifest.
// The master entries' ManifestPath values are already "pr/<N>/manifests/<device>.json"
// (written by the publish-pr job), so loadManifest works unchanged.
func getAvailablePRDevices(ctx context.Context, pr int) ([]deviceInfo, error) {
	main, err := fetchPRMainManifestContext(ctx, pr)
	if err != nil {
		return nil, err
	}

	devices := deviceInfos(main, prDeviceVersion)

	sort.Slice(devices, func(i, j int) bool { return devices[i].Name < devices[j].Name })

	return devices, nil
}

// imageTriple is the resolved (image, bmap, zst) path set for one storage.
type imageTriple struct {
	imagePath string
	imageSize int64
	bmapPath  string
	zstPath   string
}

// getImageInfo resolves the download URLs for ver on dm, preferring the triple
// matching storage ("nvme" or "sd") and falling back to the legacy fields when
// that storage has no dedicated artifacts. Keeping image+bmap+zst from one
// triple guarantees they describe the same image (no cross-storage mismatch).
func getImageInfo(dm *deviceManifest, ver, storage string) (*imageInfo, error) {
	v, ok := dm.Versions[ver]
	if !ok {
		return nil, fmt.Errorf("version %s not found in device manifest", ver)
	}
	// Guarding here rather than at the write covers `os download` and the VM
	// path too, which also resolve an image through this.
	if err := checkInstallMode(ver, v.InstallMode); err != nil {
		return nil, err
	}
	t := resolveTriple(v, storage)
	if t.imagePath == "" && t.zstPath == "" {
		return nil, fmt.Errorf("version %s has no %s image artifact", ver, storage)
	}

	info := &imageInfo{
		DownloadURL: gcsBaseURL + "/" + t.imagePath,
		ImageSize:   t.imageSize,
		Version:     ver,
		Storage:     storage,
	}
	// Select checksums from the same artifact triple, including legacy fallback.
	info.Checksum, info.ZstChecksum = v.Checksum, v.ZstChecksum
	if storage == "nvme" && v.NVMEPath != "" {
		info.Checksum, info.ZstChecksum = v.NVMEChecksum, v.NVMEZstChecksum
	} else if storage == "sd" && v.SDPath != "" {
		info.Checksum, info.ZstChecksum = v.SDChecksum, v.SDZstChecksum
	}
	if t.bmapPath != "" {
		info.BmapURL = gcsBaseURL + "/" + t.bmapPath
	}
	if t.zstPath != "" {
		info.ZstURL = gcsBaseURL + "/" + t.zstPath
	}
	return info, nil
}

// getRootfsOnlyImageInfo resolves only the explicitly-named raw artifact on a
// recovery-first release. It never consults Path/NVMEPath/SDPath, preventing a
// new CLI from silently mixing a recovery-era rootfs with stale boot firmware.
func getRootfsOnlyImageInfo(dm *deviceManifest, ver, storage string) (*imageInfo, error) {
	v, ok := dm.Versions[ver]
	if !ok {
		return nil, fmt.Errorf("version %s not found in device manifest", ver)
	}
	var t imageTriple
	switch storage {
	case "nvme":
		t = imageTriple{v.NVMERootfsOnlyPath, v.NVMERootfsOnlySizeBytes, v.NVMERootfsOnlyBmapPath, v.NVMERootfsOnlyZstPath}
	case "sd":
		t = imageTriple{v.SDRootfsOnlyPath, v.SDRootfsOnlySizeBytes, v.SDRootfsOnlyBmapPath, v.SDRootfsOnlyZstPath}
	default:
		return nil, fmt.Errorf("rootfs-only imaging does not support storage %q", storage)
	}
	if t.imagePath == "" && t.zstPath == "" {
		return nil, fmt.Errorf("version %s has no %s rootfs-only artifact", ver, storage)
	}
	info := &imageInfo{Version: ver, ImageSize: t.imageSize, Storage: storage}
	if storage == "nvme" {
		info.Checksum, info.ZstChecksum = v.NVMERootfsOnlyChecksum, v.NVMERootfsOnlyZstChecksum
	} else {
		info.Checksum, info.ZstChecksum = v.SDRootfsOnlyChecksum, v.SDRootfsOnlyZstChecksum
	}
	if t.imagePath != "" {
		info.DownloadURL = gcsBaseURL + "/" + t.imagePath
	}
	if t.bmapPath != "" {
		info.BmapURL = gcsBaseURL + "/" + t.bmapPath
	}
	if t.zstPath != "" {
		info.ZstURL = gcsBaseURL + "/" + t.zstPath
	}
	return info, nil
}

func resolveTriple(v deviceVersion, storage string) imageTriple {
	switch storage {
	case "nvme":
		if v.NVMEPath != "" {
			return imageTriple{v.NVMEPath, v.NVMESizeBytes, v.NVMEBmapPath, v.NVMEZstPath}
		}
	case "sd":
		if v.SDPath != "" {
			return imageTriple{v.SDPath, v.SDSizeBytes, v.SDBmapPath, v.SDZstPath}
		}
	}
	// Legacy fallback.
	return imageTriple{v.Path, v.SizeBytes, v.BmapPath, v.ZstPath}
}

func getOTAUpdateURL(dm *deviceManifest, ver, storageMedium string) (string, error) {
	url, _, err := getOTAArtifact(dm, ver, storageMedium)
	return url, err
}

func getOTAArtifact(dm *deviceManifest, ver string, storageMedium string) (url, commit string, err error) {
	v, ok := dm.Versions[ver]
	if !ok {
		return "", "", fmt.Errorf("version %s not found in device manifest", ver)
	}
	if storageMedium == "nvme" && v.NVMEOTAUpdatePath != "" {
		return gcsBaseURL + "/" + v.NVMEOTAUpdatePath, v.NVMEOTACommit, nil
	}
	if v.OTAUpdatePath == "" {
		return "", "", fmt.Errorf("version %s has no OTA update artifact", ver)
	}
	return gcsBaseURL + "/" + v.OTAUpdatePath, v.OTACommit, nil
}

// getLatestOTAInfoForDeviceType fetches the manifest and returns the OTA artifact
// URL and version tag for the given manifest device key. storageMedium (e.g. "nvme")
// selects the variant-specific artifact when the manifest provides one. nightly
// selects the latest prerelease version instead of the latest stable version.
func getLatestOTAInfoForDeviceType(deviceType string, storageMedium string, nightly bool) (artifactURL, latestVersion string, err error) {
	return getLatestOTAInfoForDeviceTypeContext(context.Background(), deviceType, storageMedium, nightly)
}

func getLatestOTAInfoForDeviceTypeContext(ctx context.Context, deviceType string, storageMedium string, nightly bool) (artifactURL, latestVersion string, err error) {
	main, err := fetchMainManifestContext(ctx)
	if err != nil {
		return "", "", fmt.Errorf("fetching manifest: %w", err)
	}

	dev, ok := main.Devices[deviceType]
	if !ok {
		return "", "", fmt.Errorf("device type %q not found in manifest", deviceType)
	}
	if dev.ManifestPath == "" {
		return "", "", fmt.Errorf("no manifest path for device type %q", deviceType)
	}

	dm, err := fetchDeviceManifestContext(ctx, dev.ManifestPath)
	if err != nil {
		return "", "", fmt.Errorf("fetching device manifest: %w", err)
	}

	latest := dev.Latest
	if nightly && dev.LatestNightly != "" {
		latest = dev.LatestNightly
	}
	if latest == "" {
		return "", "", fmt.Errorf("no latest version for device type %q", deviceType)
	}

	u, err := getOTAUpdateURL(dm, latest, storageMedium)
	if err != nil {
		return "", "", err
	}
	return u, latest, nil
}

// resolveOTA selects the artifact and expected revision in one lookup.
// A PR can reuse the same label across multiple revisions.
func resolveOTA(pr int, deviceType, storageMedium string, nightly bool) (url, key, commit string, err error) {
	if deviceType == "" {
		return "", "", "", fmt.Errorf("device type not reported")
	}
	if pr > 0 {
		return getPROTAInfoForDeviceType(pr, deviceType, storageMedium)
	}
	url, key, err = getLatestOTAInfoForDeviceType(deviceType, storageMedium, nightly)
	return url, key, "", err
}

// getPROTAInfoForDeviceType mirrors getLatestOTAInfoForDeviceType but resolves
// against a PR build's manifest (fetchPRMainManifest) instead of the master
// manifest. It selects the PR device's Latest version, falling back to
// LatestNightly when the PR only published a nightly-style build.
func getPROTAInfoForDeviceType(pr int, deviceType, storageMedium string) (artifactURL, version, commit string, err error) {
	main, err := fetchPRMainManifest(pr)
	if err != nil {
		return "", "", "", err
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return "", "", "", fmt.Errorf("device type %q not built by PR %d", deviceType, pr)
	}
	dm, err := fetchDeviceManifest(dev.ManifestPath)
	if err != nil {
		return "", "", "", err
	}
	ver := prDeviceVersion(dev)
	if ver == "" {
		return "", "", "", fmt.Errorf("no version for %q in PR %d", deviceType, pr)
	}
	u, commit, err := getOTAArtifact(dm, ver, storageMedium)
	if err != nil {
		return "", "", "", err
	}
	return u, ver, commit, nil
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
		return fetchPRMainManifestContext(ctx, pr)
	}
	return fetchMainManifestContext(ctx)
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
	return applyDeviceTypeAlias(main, deviceType, storage)
}

func applyDeviceTypeAlias(main *mainManifest, deviceType, storage string) (string, string, error) {
	dev := main.Devices[deviceType]
	if dev.AliasOf == "" {
		return deviceType, storage, nil
	}
	if dev.AliasStorage == "" {
		return dev.AliasOf, storage, nil
	}
	// The hint omits the requested storage: it may be invalid for the device.
	if storage != "" && storage != dev.AliasStorage {
		return "", "", fmt.Errorf("%s always installs to %s; to choose the storage, use --device-type %s with --storage",
			deviceType, dev.AliasStorage, dev.AliasOf)
	}
	return dev.AliasOf, dev.AliasStorage, nil
}

type recoveryFlashpackInfo struct {
	URL, Checksum string
	SizeBytes     int64
	Version       string
	Device        string
	Storage       string
}

func getRecoveryFlashpackInfo(dm *deviceManifest, device, version, storage string) (*recoveryFlashpackInfo, error) {
	v, ok := dm.Versions[version]
	if !ok {
		return nil, fmt.Errorf("version %s not found for %s", version, device)
	}
	var path, checksum string
	var size int64
	switch storage {
	case "nvme":
		path, checksum, size = v.NVMEFlashpackPath, v.NVMEFlashpackChecksum, v.NVMEFlashpackSizeBytes
	case "emmc":
		path, checksum, size = v.EMMCFlashpackPath, v.EMMCFlashpackChecksum, v.EMMCFlashpackSizeBytes
	default:
		return nil, fmt.Errorf("recovery flashpacks do not support storage %q", storage)
	}
	if path == "" || checksum == "" || size <= 0 {
		return nil, fmt.Errorf("version %s has no complete %s recovery flashpack", version, storage)
	}
	return &recoveryFlashpackInfo{URL: gcsBaseURL + "/" + path, Checksum: checksum, SizeBytes: size, Version: version, Device: device, Storage: storage}, nil
}

// thorFlashpackInfo is the resolved flashpack download for a Thor version.
type thorFlashpackInfo struct {
	URL       string
	Checksum  string
	SizeBytes int64
	Version   string
}

// ErrManifestUnreachable marks a manifest that could not be reached — a
// transport failure or a server error. A 404 is deliberately excluded: it means
// the build does not exist, which must not license flashing a cached one.
var ErrManifestUnreachable = errors.New("manifest unreachable")

// resolveDeviceArtifact fetches deviceType's manifest and resolves which
// version to install: the explicit one, or the latest stable / nightly, or the
// PR build when pr > 0 (pr/<N>/, written by the wendyos-builder publish-pr job).
func resolveDeviceArtifact(deviceType, version string, nightly bool, pr int) (*deviceManifest, string, error) {
	return resolveDeviceArtifactContext(context.Background(), deviceType, version, nightly, pr)
}

func resolveDeviceArtifactContext(ctx context.Context, deviceType, version string, nightly bool, pr int) (*deviceManifest, string, error) {
	var main *mainManifest
	var err error
	if pr > 0 {
		main, err = fetchPRMainManifestContext(ctx, pr)
	} else {
		main, err = fetchMainManifestContext(ctx)
	}
	if err != nil {
		return nil, "", fmt.Errorf("fetching manifest: %w", err)
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		if pr > 0 {
			return nil, "", fmt.Errorf("%s not built by PR %d", deviceType, pr)
		}
		return nil, "", fmt.Errorf("%s not found in manifest", deviceType)
	}
	dm, err := fetchDeviceManifestContext(ctx, dev.ManifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("fetching device manifest: %w", err)
	}
	if version == "" {
		switch {
		case pr > 0:
			version = prDeviceVersion(dev)
		case nightly && dev.LatestNightly != "":
			version = dev.LatestNightly
		default:
			version = dev.Latest
		}
	}
	if version == "" {
		return nil, "", fmt.Errorf("no version available for %s", deviceType)
	}
	return dm, version, nil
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
