// Package osimage resolves WendyOS release artifacts independently of drive
// selection, host privileges and terminal prompts.
package osimage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

const BaseURL = "https://storage.googleapis.com/wendyos-images-public"

// Catalog is the top-level manifest fetched from GCS master.json.
type Catalog struct {
	Devices  map[string]Device `json:"devices"`
	Firmware map[string]Device `json:"firmware,omitempty"`
}

// Device describes a single device entry in the main manifest.
type Device struct {
	Latest        string `json:"latest"`
	LatestNightly string `json:"latest_nightly"`
	ManifestPath  string `json:"manifest_path"`
	Stability     string `json:"stability"`
	// An alias stays listed for units that still report it; it stands for
	// AliasStorage of AliasOf, so pickers offer only AliasOf.
	AliasOf      string `json:"alias_of,omitempty"`
	AliasStorage string `json:"alias_storage,omitempty"`
}

// Manifest contains version info for a specific device.
type Manifest struct {
	DeviceID string             `json:"device_id"`
	Versions map[string]Version `json:"versions"`
}

// Version describes one OS image version.
type Version struct {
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
	Extensions     []Extension `json:"extensions,omitempty"`
	BuiltinDrivers []string    `json:"builtin_drivers,omitempty"`
	Devkit         *struct {
		KernelVersion string `json:"kernel_version"`
	} `json:"devkit,omitempty"`
}

// Extension is one driver add-on in a version's extensions[]. The fields
// mirror the publisher's ExtensionMetadata and map onto the agent's DriverSpec.
type Extension struct {
	Name          string   `json:"name"`
	Version       string   `json:"version,omitempty"`
	KernelVersion string   `json:"kernel_version"`
	Path          string   `json:"path"`
	SHA256        string   `json:"sha256"`
	SizeBytes     int64    `json:"size_bytes"`
	Signature     string   `json:"signature,omitempty"`
	ModulesLoad   []string `json:"modules_load,omitempty"`
}

// Image describes a downloadable OS image.
type Image struct {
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

// mainManifestMemo keeps the master manifests one command has downloaded, by
// URL, so that its steps (alias lookup, driver pinning, the device list) share
// one download.
type mainManifestMemo struct {
	mu    sync.Mutex
	byURL map[string]*Catalog
}

type mainManifestMemoKey struct{}

// WithCatalogCache returns a context under which each master manifest is
// downloaded at most once. A failed download is not kept, so the next step that
// needs the manifest tries again. The manifest is shared: do not modify it.
func WithCatalogCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(mainManifestMemoKey{}).(*mainManifestMemo); ok {
		return ctx
	}
	return context.WithValue(ctx, mainManifestMemoKey{}, &mainManifestMemo{byURL: make(map[string]*Catalog)})
}

// memoizedMainManifest returns the master manifest at url, downloading it with
// download unless ctx's memo already holds it.
func memoizedMainManifest(ctx context.Context, url string, download func() (*Catalog, error)) (*Catalog, error) {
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

func FetchCatalog(ctx context.Context) (*Catalog, error) {
	return memoizedMainManifest(ctx, BaseURL+"/manifests/master.json", func() (*Catalog, error) {
		return downloadMainManifest(ctx)
	})
}

func downloadMainManifest(ctx context.Context) (*Catalog, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/manifests/master.json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching main manifest: %w: %w", ErrManifestUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("manifest returned status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: manifest returned status %d", ErrManifestUnreachable, resp.StatusCode)
	}

	var m Catalog
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding main manifest: %w", err)
	}
	return &m, nil
}

func FetchManifest(ctx context.Context, path string) (*Manifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	url := BaseURL + "/" + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching device manifest: %w: %w", ErrManifestUnreachable, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("device manifest returned status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: device manifest returned status %d", ErrManifestUnreachable, resp.StatusCode)
	}

	var dm Manifest
	if err := json.NewDecoder(resp.Body).Decode(&dm); err != nil {
		return nil, fmt.Errorf("decoding device manifest: %w", err)
	}
	return &dm, nil
}

// PRBasePath returns the GCS path prefix under which a PR build's manifests
// and images are published, e.g. "pr/123/".
func PRBasePath(pr int) string {
	return fmt.Sprintf("pr/%d/", pr)
}

// FetchPRCatalog fetches the per-PR master manifest written by the
// wendyos-builder publish-pr job.
func FetchPRCatalog(ctx context.Context, pr int) (*Catalog, error) {
	url := BaseURL + "/" + PRBasePath(pr) + "manifests/master.json"
	return memoizedMainManifest(ctx, url, func() (*Catalog, error) {
		return downloadPRMainManifest(ctx, pr, url)
	})
}

func downloadPRMainManifest(ctx context.Context, pr int, url string) (*Catalog, error) {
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

	var m Catalog
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding PR %d manifest: %w", pr, err)
	}
	return &m, nil
}

// PRVersion resolves the version tag to install/update for a PR device
// entry: the PR's Latest version, falling back to LatestNightly when the PR
// only published a nightly-style build. The publish-pr job always writes with
// --nightly, so Latest is empty and LatestNightly carries the "pr-N" tag —
// every PR device entry hits the fallback in practice. Shared by
// the device picker and PROTA so the two stay
// consistent.
func PRVersion(dev Device) string {
	if dev.Latest != "" {
		return dev.Latest
	}
	return dev.LatestNightly
}

// imageTriple is the resolved (image, bmap, zst) path set for one storage.
type imageTriple struct {
	imagePath string
	imageSize int64
	bmapPath  string
	zstPath   string
}

// ResolveImage resolves the download URLs for ver on dm, preferring the triple
// matching storage ("nvme" or "sd") and falling back to the legacy fields when
// that storage has no dedicated artifacts. Keeping image+bmap+zst from one
// triple guarantees they describe the same image (no cross-storage mismatch).
func ResolveImage(dm *Manifest, ver, storage string) (*Image, error) {
	v, ok := dm.Versions[ver]
	if !ok {
		return nil, fmt.Errorf("version %s not found in device manifest", ver)
	}
	// Guarding here rather than at the write covers `os download` and the VM
	// path too, which also resolve an image through this.
	if err := CheckInstallMode(ver, v.InstallMode); err != nil {
		return nil, err
	}
	t := resolveTriple(v, storage)
	if t.imagePath == "" && t.zstPath == "" {
		return nil, fmt.Errorf("version %s has no %s image artifact", ver, storage)
	}

	info := &Image{
		DownloadURL: BaseURL + "/" + t.imagePath,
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
		info.BmapURL = BaseURL + "/" + t.bmapPath
	}
	if t.zstPath != "" {
		info.ZstURL = BaseURL + "/" + t.zstPath
	}
	return info, nil
}

// ResolveRootfsOnly resolves only the explicitly-named raw artifact on a
// recovery-first release. It never consults Path/NVMEPath/SDPath, preventing a
// new CLI from silently mixing a recovery-era rootfs with stale boot firmware.
func ResolveRootfsOnly(dm *Manifest, ver, storage string) (*Image, error) {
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
	info := &Image{Version: ver, ImageSize: t.imageSize, Storage: storage}
	if storage == "nvme" {
		info.Checksum, info.ZstChecksum = v.NVMERootfsOnlyChecksum, v.NVMERootfsOnlyZstChecksum
	} else {
		info.Checksum, info.ZstChecksum = v.SDRootfsOnlyChecksum, v.SDRootfsOnlyZstChecksum
	}
	if t.imagePath != "" {
		info.DownloadURL = BaseURL + "/" + t.imagePath
	}
	if t.bmapPath != "" {
		info.BmapURL = BaseURL + "/" + t.bmapPath
	}
	if t.zstPath != "" {
		info.ZstURL = BaseURL + "/" + t.zstPath
	}
	return info, nil
}

func resolveTriple(v Version, storage string) imageTriple {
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

func OTAURL(dm *Manifest, ver, storageMedium string) (string, error) {
	url, _, err := OTAArtifact(dm, ver, storageMedium)
	return url, err
}

func OTAArtifact(dm *Manifest, ver string, storageMedium string) (url, commit string, err error) {
	v, ok := dm.Versions[ver]
	if !ok {
		return "", "", fmt.Errorf("version %s not found in device manifest", ver)
	}
	if storageMedium == "nvme" && v.NVMEOTAUpdatePath != "" {
		return BaseURL + "/" + v.NVMEOTAUpdatePath, v.NVMEOTACommit, nil
	}
	if v.OTAUpdatePath == "" {
		return "", "", fmt.Errorf("version %s has no OTA update artifact", ver)
	}
	return BaseURL + "/" + v.OTAUpdatePath, v.OTACommit, nil
}

// LatestOTA fetches the manifest and returns the OTA artifact
// URL and version tag for the given manifest device key. storageMedium (e.g. "nvme")
// selects the variant-specific artifact when the manifest provides one. nightly
// selects the latest prerelease version instead of the latest stable version.
func LatestOTA(ctx context.Context, deviceType string, storageMedium string, nightly bool) (artifactURL, latestVersion string, err error) {
	main, err := FetchCatalog(ctx)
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

	dm, err := FetchManifest(ctx, dev.ManifestPath)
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

	u, err := OTAURL(dm, latest, storageMedium)
	if err != nil {
		return "", "", err
	}
	return u, latest, nil
}

// ResolveOTA selects the artifact and expected revision in one lookup.
// A PR can reuse the same label across multiple revisions.
func ResolveOTA(ctx context.Context, pr int, deviceType, storageMedium string, nightly bool) (url, key, commit string, err error) {
	if deviceType == "" {
		return "", "", "", fmt.Errorf("device type not reported")
	}
	if pr > 0 {
		return PROTA(ctx, pr, deviceType, storageMedium)
	}
	url, key, err = LatestOTA(ctx, deviceType, storageMedium, nightly)
	return url, key, "", err
}

// PROTA mirrors LatestOTA but resolves
// against a PR build's manifest (FetchPRCatalog) instead of the master
// manifest. It selects the PR device's Latest version, falling back to
// LatestNightly when the PR only published a nightly-style build.
func PROTA(ctx context.Context, pr int, deviceType, storageMedium string) (artifactURL, version, commit string, err error) {
	main, err := FetchPRCatalog(ctx, pr)
	if err != nil {
		return "", "", "", err
	}
	dev, ok := main.Devices[deviceType]
	if !ok || dev.ManifestPath == "" {
		return "", "", "", fmt.Errorf("device type %q not built by PR %d", deviceType, pr)
	}
	dm, err := FetchManifest(ctx, dev.ManifestPath)
	if err != nil {
		return "", "", "", err
	}
	ver := PRVersion(dev)
	if ver == "" {
		return "", "", "", fmt.Errorf("no version for %q in PR %d", deviceType, pr)
	}
	u, commit, err := OTAArtifact(dm, ver, storageMedium)
	if err != nil {
		return "", "", "", err
	}
	return u, ver, commit, nil
}

func ResolveAlias(main *Catalog, deviceType, storage string) (string, string, error) {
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

type Flashpack struct {
	URL, Checksum string
	SizeBytes     int64
	Version       string
	Device        string
	Storage       string
}

func ResolveFlashpack(dm *Manifest, device, version, storage string) (*Flashpack, error) {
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
	return &Flashpack{URL: BaseURL + "/" + path, Checksum: checksum, SizeBytes: size, Version: version, Device: device, Storage: storage}, nil
}

// ErrManifestUnreachable marks a manifest that could not be reached — a
// transport failure or a server error. A 404 is deliberately excluded: it means
// the build does not exist, which must not license flashing a cached one.
var ErrManifestUnreachable = errors.New("manifest unreachable")

// ResolveVersion fetches deviceType's manifest and resolves which
// version to install: the explicit one, or the latest stable / nightly, or the
// PR build when pr > 0 (pr/<N>/, written by the wendyos-builder publish-pr job).
func ResolveVersion(ctx context.Context, deviceType, version string, nightly bool, pr int) (*Manifest, string, error) {
	var main *Catalog
	var err error
	if pr > 0 {
		main, err = FetchPRCatalog(ctx, pr)
	} else {
		main, err = FetchCatalog(ctx)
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
	dm, err := FetchManifest(ctx, dev.ManifestPath)
	if err != nil {
		return nil, "", fmt.Errorf("fetching device manifest: %w", err)
	}
	if version == "" {
		switch {
		case pr > 0:
			version = PRVersion(dev)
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

// SupportedInstallMode reports whether a version's artifact is one this build
// can write: an unknown mode means it is not a writable disk image.
func SupportedInstallMode(mode string) bool {
	return mode == "" || mode == "recovery"
}

// CheckInstallMode rejects a version this build cannot install. It runs before
// anything is elevated, confirmed or enrolled, so nothing is left behind.
func CheckInstallMode(version, mode string) error {
	if SupportedInstallMode(mode) {
		return nil
	}
	return fmt.Errorf("version %s installs in %q mode, which this version of wendy cannot perform; update wendy",
		version, mode)
}
