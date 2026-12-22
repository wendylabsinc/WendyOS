package agentupgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/download"
	"github.com/wendylabsinc/wendy/go/internal/shared/githubapi"
	"github.com/wendylabsinc/wendy/go/osimage"
)

// Resolver selects a published agent from the manifest or GitHub releases.
// Its zero value uses anonymous requests and the default resumable download policy.
type Resolver struct {
	GitHubToken    string
	DownloadPolicy download.Policy
}

func (r Resolver) policy() download.Policy {
	if r.DownloadPolicy == (download.Policy{}) {
		return download.Default()
	}
	return r.DownloadPolicy
}

const githubReleasesURL = "https://api.github.com/repos/wendylabsinc/wendy-agent/releases"

// Manifest indexes wendy-agent versions published to GCS. It mirrors the
// master.json conventions in manifest.go; Latest points at the newest stable
// version and LatestNightly at the newest prerelease.
type Manifest struct {
	Latest        string                     `json:"latest"`
	LatestNightly string                     `json:"latest_nightly"`
	Versions      map[string]ManifestVersion `json:"versions"`
}

// ManifestVersion.Artifacts is keyed by manifestArtifactKey(osName, arch):
// bare GOARCH ("amd64", "arm64") for the legacy Linux tarballs, and
// "darwin-<arch>" (e.g. "darwin-arm64") for the macOS app-bundle zip.
type ManifestVersion struct {
	IsNightly bool                        `json:"is_nightly"`
	Artifacts map[string]ManifestArtifact `json:"artifacts"`
}

// ManifestArtifact describes the downloadable archive for a target.
type ManifestArtifact struct {
	Path      string `json:"path"`     // bucket-relative, joined as osimage.BaseURL + "/" + Path
	Checksum  string `json:"checksum"` // sha256 hex of the artifact (.tar.gz on linux, .zip on darwin)
	SizeBytes int64  `json:"size_bytes"`
}

// manifestArtifactKey returns the key under ManifestVersion.Artifacts for
// osName/arch: the bare arch for every platform except darwin, which is keyed
// "darwin-<arch>" to distinguish the macOS app-bundle zip from the legacy
// Linux tarballs.
func manifestArtifactKey(osName, arch string) string {
	if strings.EqualFold(osName, "darwin") {
		return "darwin-" + arch
	}
	return arch
}

// PlatformLabel renders osName/arch for user-facing messages and error
// wording: "macos/<arch>" for darwin, "linux/<arch>" otherwise.
func PlatformLabel(osName, arch string) string {
	if strings.EqualFold(osName, "darwin") {
		return "macos/" + arch
	}
	return "linux/" + arch
}

func fetchAgentManifestFrom(ctx context.Context, baseURL string) (*Manifest, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/agent/manifest.json", nil)
	if err != nil {
		return nil, fmt.Errorf("creating agent manifest request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching agent manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent manifest returned status %d", resp.StatusCode)
	}
	var m Manifest
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("decoding agent manifest: %w", err)
	}
	return &m, nil
}

func fetchAgentManifest(ctx context.Context) (*Manifest, error) {
	return fetchAgentManifestFrom(ctx, osimage.BaseURL)
}

// extractAgentFromTarGz reads a gzipped tar stream and returns the bytes of the
// file whose name ends in "wendy-agent".
func extractAgentFromTarGz(r io.Reader) ([]byte, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("opening gzip reader: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg && strings.HasSuffix(hdr.Name, "wendy-agent") {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, fmt.Errorf("reading binary from tar: %w", err)
			}
			return data, nil
		}
	}
	return nil, fmt.Errorf("wendy-agent binary not found in tarball")
}

func agentVersionFromManifest(m *Manifest, nightly bool) (string, error) {
	v := m.Latest
	if nightly {
		v = m.LatestNightly
	}
	if v == "" {
		if nightly {
			return "", fmt.Errorf("agent manifest has no latest_nightly version")
		}
		return "", fmt.Errorf("agent manifest has no latest version")
	}
	return v, nil
}

// ResolveVersion returns the latest wendy-agent version tag for the channel,
// preferring the GCS manifest and falling back to GitHub releases on any GCS miss.
func (r Resolver) ResolveVersion(ctx context.Context, nightly bool) (version, source string, err error) {
	if m, mErr := fetchAgentManifest(ctx); mErr == nil {
		if v, vErr := agentVersionFromManifest(m, nightly); vErr == nil {
			return v, "gcs", nil
		}
	}

	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	rel, err := r.fetchAgentRelease(ctx, nightly)
	if err != nil {
		return "", "", err
	}
	return rel.TagName, "github", nil
}

// DownloadFromGCS downloads and verifies the agent artifact for
// osName/arch from the manifest, returning the raw payload bytes. For darwin
// the payload is the app-bundle zip, returned verbatim (the Swift agent
// extracts/verifies it); for every other OS it's the extracted ELF binary
// pulled out of the .tar.gz.
func (r Resolver) DownloadFromGCS(ctx context.Context, baseURL string, m *Manifest, osName, arch string, nightly bool) ([]byte, string, error) {
	version, err := agentVersionFromManifest(m, nightly)
	if err != nil {
		return nil, "", err
	}
	ver, ok := m.Versions[version]
	if !ok {
		return nil, "", fmt.Errorf("agent manifest missing version entry %q", version)
	}
	art, ok := ver.Artifacts[manifestArtifactKey(osName, arch)]
	if !ok || art.Path == "" {
		return nil, "", fmt.Errorf("agent manifest has no %s artifact for version %s", PlatformLabel(osName, arch), version)
	}

	// The GCS payload is a .tar.gz on every platform except darwin, where it's
	// the raw app-bundle .zip — keep the error wording accurate to what's
	// actually being fetched without touching the non-darwin (tarball) text
	// pinned by existing tests.
	artifactNoun := "agent tarball"
	if strings.EqualFold(osName, "darwin") {
		artifactNoun = "agent artifact"
	}

	// No deadline on the transfer: it follows the resumable download policy, like an OS image.
	var raw download.Buffer
	if err := r.policy().Download(ctx, baseURL+"/"+art.Path, &raw, 0, nil); err != nil {
		var status download.StatusError
		if errors.As(err, &status) {
			return nil, "", fmt.Errorf("%s returned status %d", artifactNoun, int(status))
		}
		return nil, "", fmt.Errorf("downloading %s: %w", artifactNoun, err)
	}
	if art.Checksum != "" {
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != art.Checksum {
			return nil, "", fmt.Errorf("%s checksum mismatch: manifest %s, got %s", artifactNoun, art.Checksum, got)
		}
	}
	if strings.EqualFold(osName, "darwin") {
		if !isZipArchive(raw) {
			return nil, "", fmt.Errorf("downloaded macOS agent artifact is not a zip archive")
		}
		return raw, version, nil
	}
	bin, err := extractAgentFromTarGz(bytes.NewReader(raw))
	if err != nil {
		return nil, "", err
	}
	return bin, version, nil
}

// ResolveArtifact returns the wendy-agent release artifact for
// osName/arch, preferring GCS (to avoid GitHub rate limits) and falling back
// to GitHub releases on any GCS miss. On darwin the payload is the raw
// app-bundle zip; on every other OS it's the extracted ELF binary. version is
// the resolved version tag; source is "gcs" or "github".
func (r Resolver) ResolveArtifact(ctx context.Context, osName, arch string, nightly bool) (payload []byte, version, source string, err error) {
	if m, mErr := fetchAgentManifest(ctx); mErr == nil {
		bin, ver, dErr := r.DownloadFromGCS(ctx, osimage.BaseURL, m, osName, arch, nightly)
		if dErr == nil {
			return bin, ver, "gcs", nil
		}
		// A cancelled download (Ctrl+C) is not a GCS miss to retry on GitHub.
		if ctx.Err() != nil {
			return nil, "", "", dErr
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, "", "", err
	}
	rel, err := r.fetchAgentRelease(ctx, nightly)
	if err != nil {
		return nil, "", "", err
	}
	asset, err := matchAgentReleaseAsset(rel.Assets, osName, arch, rel.TagName)
	if err != nil {
		return nil, "", "", err
	}
	raw, err := r.DownloadReleaseAsset(ctx, *asset)
	if err != nil {
		return nil, "", "", err
	}
	if strings.EqualFold(osName, "darwin") {
		if !isZipArchive(raw) {
			return nil, "", "", fmt.Errorf("downloaded macOS agent artifact is not a zip archive")
		}
		return raw, rel.TagName, "github", nil
	}
	bin, err := extractAgentFromTarGz(bytes.NewReader(raw))
	if err != nil {
		return nil, "", "", err
	}
	return bin, rel.TagName, "github", nil
}

// CheckDarwinArtifactVersion guards against a macOS-specific version-skew
// window: the mac build runs in a separate, slower job from the GCS manifest
// publish, so "latest" can advance to a release whose macOS zip doesn't exist
// anywhere yet. In that window ResolveArtifact's GitHub fallback finds
// the newest release that DOES have a mac asset — which can be the version
// the Mac already runs — so uploading it would be a silent no-op update that
// still prints success and, worse, loops forever on every future check.
// Callers that independently resolved a target release version should pass
// it here alongside the version of the artifact ResolveArtifact actually
// returned; a mismatch fails loudly instead of uploading. target/actual is
// empty or equal in the common case (no skew), where this is a no-op. Only
// darwin is checked: non-darwin platforms publish tarball and manifest
// together, so there is no equivalent skew window to guard against.
func CheckDarwinArtifactVersion(osName, target, actual string) error {
	if !strings.EqualFold(osName, "darwin") {
		return nil
	}
	if target == "" || actual == "" || target == actual {
		return nil
	}
	return fmt.Errorf("macOS agent artifact for %s is not published yet (latest available: %s); try again once the release completes", target, actual)
}

// matchAgentReleaseAsset finds the release asset for osName/arch: darwin
// matches "wendy-agent-macos-<arch>-" + ".zip", everything else matches the
// legacy "wendy-agent-linux-<arch>-" + ".tar.gz" prefix/suffix.
func matchAgentReleaseAsset(assets []ReleaseAsset, osName, arch, tagName string) (*ReleaseAsset, error) {
	var assetPrefix, assetSuffix string
	if strings.EqualFold(osName, "darwin") {
		assetPrefix = fmt.Sprintf("wendy-agent-macos-%s-", arch)
		assetSuffix = ".zip"
	} else {
		assetPrefix = fmt.Sprintf("wendy-agent-linux-%s-", arch)
		assetSuffix = ".tar.gz"
	}
	for i := range assets {
		a := assets[i]
		if strings.HasPrefix(a.Name, assetPrefix) && strings.HasSuffix(a.Name, assetSuffix) {
			return &a, nil
		}
	}
	return nil, fmt.Errorf("no asset for %s in release %s", PlatformLabel(osName, arch), tagName)
}

// ReleaseAsset identifies a published GitHub release artifact.
type ReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubReleaseFull struct {
	TagName    string         `json:"tag_name"`
	Prerelease bool           `json:"prerelease"`
	Assets     []ReleaseAsset `json:"assets"`
}

func (r Resolver) fetchAgentRelease(ctx context.Context, nightly bool) (*githubReleaseFull, error) {
	client := githubapi.NewClient(30 * time.Second)

	if !nightly {
		req, err := githubapi.NewGetRequest(ctx, githubReleasesURL+"/latest", r.GitHubToken)
		if err != nil {
			return nil, fmt.Errorf("creating GitHub API request: %w", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("fetching latest release: %w", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
		}

		var release githubReleaseFull
		if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
			return nil, fmt.Errorf("decoding release: %w", err)
		}
		return &release, nil
	}

	// For nightly, list releases and find the latest prerelease.
	req, err := githubapi.NewGetRequest(ctx, githubReleasesURL, r.GitHubToken)
	if err != nil {
		return nil, fmt.Errorf("creating GitHub API request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var releases []githubReleaseFull
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("decoding releases: %w", err)
	}

	for _, r := range releases {
		if r.Prerelease {
			return &r, nil
		}
	}

	return nil, fmt.Errorf("no nightly (prerelease) found")
}

// DownloadReleaseAsset downloads asset and returns its raw bytes,
// unmodified. Callers that need the extracted linux ELF (rather than the raw
// tarball) call extractAgentFromTarGz on the result themselves.
// The transfer has no deadline: it follows the resumable download policy, like an OS
// image. Every attempt asks GitHub again, so it gets a fresh CDN URL.
func (r Resolver) DownloadReleaseAsset(ctx context.Context, asset ReleaseAsset) ([]byte, error) {
	var raw download.Buffer
	if err := r.policy().Download(ctx, asset.BrowserDownloadURL, &raw, 0, nil); err != nil {
		return nil, fmt.Errorf("downloading asset: %w", err)
	}
	return raw, nil
}
