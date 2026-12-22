package imagebuild

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/distribution/reference"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectservices"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// DeployFingerprint records what was last successfully deployed for a given app
// or service to a given device from this machine. It lets run paths skip the
// whole build → OCI export → chunk-diff → reassemble pipeline when nothing that
// could affect the image or effective service configuration has changed. The
// single-container path also uses it to ensure the existing container
// is running without recreating it.
//
// This is a best-effort optimization: a local fingerprint identifies a candidate
// deployment, and device queries verify its layers, container, and running state.
// A missing or mismatched fingerprint or failed verification falls back to the
// normal deploy. Once verified, lifecycle errors are returned to the caller
// without rebuilding or redeploying.
type DeployFingerprint struct {
	// InputHash is computed by computeBuildInputHash over everything that can
	// affect a single built image, or by a service desired-state hash that also
	// includes its create-time configuration.
	InputHash string `json:"inputHash"`
	// AppVersion is the wendy.json version at deploy time, used as a cheap
	// cross-check against the version the device reports.
	AppVersion string `json:"appVersion,omitempty"`
	// LayerDiffIDs are the uncompressed layer diff IDs of the image content that
	// was actually pushed to this device on the last successful deploy. A skip is
	// only permitted when the device still holds every one of these layers (see
	// deviceHasAllLayers): an unchanged input hash alone does not prove the device
	// still has the content — blobs can be GC'd, a partial push can leave the
	// manifest without its blobs, or the local base image can be rebuilt without
	// changing the hash. Verifying the layers are present closes the WDY-1824 hole
	// where the CLI skipped the push and reported success while the device kept
	// running a stale/partial image. Empty (e.g. recorded by a path that doesn't
	// surface diff IDs) means "cannot verify" → never skip.
	LayerDiffIDs []string `json:"layerDiffIds,omitempty"`
}

// deployRuntimeIdentity is the subset of a single-container deployment that
// affects the container the agent creates. Build-only and CLI-only settings
// are deliberately absent: changing a readiness probe or a host-side hook must
// not invalidate an otherwise reusable container, while changing resources,
// entitlements, isolation, framework wiring, arguments, environment, or the
// restart policy must.
//
// Keep AppConfig as a value so newly-added device runtime fields fail safe: they
// are included unless runtimeAppConfig explicitly clears them below.
type deployRuntimeIdentity struct {
	AppConfig     appconfig.AppConfig    `json:"appConfig"`
	UserArgs      []string               `json:"userArgs,omitempty"`
	Env           []string               `json:"env,omitempty"`
	RestartPolicy *agentpb.RestartPolicy `json:"restartPolicy,omitempty"`
}

// ComputeDeployDesiredHash combines the already-computed build-input hash
// (Dockerfile/context, target platform, build args, and deploy environment)
// with the effective create/start configuration. The old fast path used the
// build hash directly, which meant a resource, entitlement, isolation,
// user-arg, or restart-policy-only change could incorrectly leave the old
// container running.
func ComputeDeployDesiredHash(buildInputHash string, appCfg *appconfig.AppConfig, userArgs, env []string, restartPolicy *agentpb.RestartPolicy) (string, error) {
	if buildInputHash == "" || appCfg == nil {
		return "", fmt.Errorf("build input hash and app config are required")
	}

	runtimeCfg := *appCfg
	// These fields influence local build selection, native file deployment, or
	// CLI lifecycle behavior, but are not consumed when the Linux container is
	// created. Excluding them lets readiness/hook-only edits retain the running
	// container without weakening device-runtime correctness.
	runtimeCfg.Platform = ""
	runtimeCfg.Xcode = nil
	runtimeCfg.Run = nil // effective arguments are carried separately below
	runtimeCfg.Readiness = nil
	hook := projectservices.AgentHook(appCfg)
	if hook != "" {
		runtimeCfg.Hooks = &appconfig.HooksConfig{
			PostStart: &appconfig.HookCommand{Agent: hook},
		}
	} else {
		runtimeCfg.Hooks = nil
	}
	runtimeCfg.Python = nil
	runtimeCfg.Files = nil
	runtimeCfg.Brewfile = ""
	runtimeCfg.Env = nil // resolved values are carried separately below
	runtimeCfg.Services = nil

	payload, err := json.Marshal(deployRuntimeIdentity{
		AppConfig:     runtimeCfg,
		UserArgs:      userArgs,
		Env:           env,
		RestartPolicy: restartPolicy,
	})
	if err != nil {
		return "", fmt.Errorf("marshaling deploy runtime identity: %w", err)
	}

	h := sha256.New()
	io.WriteString(h, "wendy-deploy-desired-state-v1\n")
	io.WriteString(h, buildInputHash)
	h.Write([]byte{'\n'})
	h.Write(payload)
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// DeployFingerprintPath returns the on-disk location for an app+device
// fingerprint. deviceKey identifies the target device (see deviceFingerprintKey).
func DeployFingerprintPath(appID, deviceKey string) (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cacheDir, "wendy", "deploy")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := sanitizeCacheKey(appID) + "_" + sanitizeCacheKey(deviceKey) + ".json"
	return filepath.Join(dir, name), nil
}

// sanitizeCacheKey makes a string safe to use as a filename component.
func sanitizeCacheKey(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

func LoadDeployFingerprint(appID, deviceKey string) (*DeployFingerprint, bool) {
	p, err := DeployFingerprintPath(appID, deviceKey)
	if err != nil {
		return nil, false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var fp DeployFingerprint
	if err := json.Unmarshal(data, &fp); err != nil {
		return nil, false
	}
	if fp.InputHash == "" {
		return nil, false
	}
	return &fp, true
}

func SaveDeployFingerprint(appID, deviceKey string, fp DeployFingerprint) {
	p, err := DeployFingerprintPath(appID, deviceKey)
	if err != nil {
		return
	}
	data, err := json.Marshal(fp)
	if err != nil {
		return
	}
	// Best-effort: a failed write just means the next run rebuilds.
	_ = os.WriteFile(p, data, 0o644)
}

// ComputeBuildInputHash hashes everything that can change the built image:
// the resolved Dockerfile contents, the build context files (honoring
// .dockerignore conservatively), and the sorted build args + platform. deployEnv
// is hashed too — it is applied at container create rather than at build, so a
// changed env must still force a redeploy even when the image is identical.
//
// Correctness rule: the hash MUST change whenever anything buildkit could use
// changes. We therefore over-approximate — we hash the whole context minus
// .dockerignore'd paths (a superset of what COPY/ADD can pull in), and any
// .dockerignore pattern we cannot confidently parse is simply not applied (so a
// file is hashed rather than skipped). This can only cause an unnecessary
// rebuild, never a missed change. The context digest cache (contextdigest.go)
// keeps that rule: it serves a digest only for a file whose identity has not
// changed since it was read.
//
// Callers that can only use the hash with digest-pinned bases go through
// pinnedBuildInputHash, which skips the context for an unpinned Dockerfile.
func (builderHost *Builder) ComputeBuildInputHash(cwd, dockerfile, platform, backend string, buildArgs map[string]string, deployEnv []string) (string, error) {
	// BuildKit follows a symlinked context root (wendy run --prefix ./link, a
	// symlinked $PWD or Compose context), but filepath.WalkDir does not
	// descend into one: it would hash no context files at all. Walk the real
	// directory, and key the digest cache on it, so a context reached through
	// a link and directly share one cache.
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", fmt.Errorf("resolving build context for fingerprint: %w", err)
	}

	h := sha256.New()
	// Salt for the deploy fingerprint. Changing this string invalidates every
	// recorded fingerprint, forcing one honest rebuild per app — do that
	// whenever the hash inputs below change (as they did when the effective
	// Stagefile backend was added, and again when the context became one
	// line per file, directory and symlink, with mode bits, content digests
	// and quoted args and env, WDY-3216). Never reuse an earlier salt: v1, v2
	// and the bare string are taken.
	io.WriteString(h, "wendy-deploy-fingerprint-v3\n")
	io.WriteString(h, "platform="+platform+"\n")
	io.WriteString(h, "backend="+backend+"\n")

	// deployEnv arrives sorted from resolveServiceEnv; --env order is the
	// user's and is hashed as given. Env entries, arg names and arg values
	// are quoted so a newline or '=' inside one cannot spell another set.
	for _, kv := range deployEnv {
		fmt.Fprintf(h, "env %q\n", kv)
	}

	keys := make([]string, 0, len(buildArgs))
	for k := range buildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(h, "arg %q=%q\n", k, buildArgs[k])
	}

	// Resolve and hash the Dockerfile.
	dfPath := filepath.Join(root, "Dockerfile")
	if dockerfile != "" {
		resolved, err := builderHost.ConfinedDockerfilePath(root, dockerfile)
		if err != nil {
			return "", err
		}
		dfPath = resolved
	}
	dfData, err := os.ReadFile(dfPath)
	if err != nil {
		return "", fmt.Errorf("reading Dockerfile for fingerprint: %w", err)
	}
	io.WriteString(h, fmt.Sprintf("dockerfile %d\n", len(dfData)))
	h.Write(dfData)

	// Hash the build context, honoring the ignore file the build itself uses:
	// BuildKit gives <dockerfile>.dockerignore precedence over .dockerignore
	// (the Stagefile flow derives a deny-all allowlist there), so the walk must
	// follow the same file or it hashes paths the build can never see.
	ignore := loadDockerIgnoreForBuild(root, dfPath)
	type contextEntry struct {
		rel    string
		info   fs.FileInfo
		target string // a symlink's target
	}
	var entries []contextEntry
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && ignore.Matches(rel+"/") {
				return filepath.SkipDir
			}
		} else if ignore.Matches(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		e := contextEntry{rel: rel, info: info}
		switch mode := info.Mode(); {
		case mode.IsDir(), mode.IsRegular():
		case mode&fs.ModeSymlink != 0:
			if e.target, err = os.Readlink(p); err != nil {
				return err
			}
		default:
			return nil // sockets, pipes and devices: COPY does not recreate them
		}
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("walking build context for fingerprint: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })

	// Each entry contributes one line with its quoted path, for everything
	// COPY recreates: a directory (empty ones too) with its mode bits, a
	// symlink (copied as a link) with its target, and a file with its mode
	// bits and content digest. A settled file's digest comes from the context
	// digest cache while its identity is unchanged, so a warm run stats the
	// context instead of reading it.
	digests := OpenContextDigestCache(root, dfPath, ContextDigestClock())
	for _, e := range entries {
		switch mode := e.info.Mode(); {
		case mode.IsDir():
			fmt.Fprintf(h, "dir %q %v\n", e.rel, mode&copiedModeBits)
		case mode&fs.ModeSymlink != 0:
			fmt.Fprintf(h, "link %q %q\n", e.rel, e.target)
		default:
			digest, err := digests.FileDigest(filepath.Join(root, filepath.FromSlash(e.rel)), e.rel, e.info)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "file %q %v %s\n", e.rel, mode&copiedModeBits, digest)
		}
	}
	digests.Save()

	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// copiedModeBits are the mode bits COPY keeps: the permissions plus setuid,
// setgid and sticky. computeBuildInputHash prints them with %v, which never
// contains a space: 'u', 'g' and 't' for those three (or '-' for none), then
// the nine permission characters, as in "urwxr-xr-x".
const copiedModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// PinnedBuildInputHash returns computeBuildInputHash's result for a Dockerfile
// whose bases are all content-pinned (see dockerfileBasesContentPinned), and
// pinned=false without touching the build context otherwise. Every consumer of
// the hash (the single-service fast path and fingerprint, Compose and
// multi-service push skips, watch preservation) already requires pinned bases,
// so checking first changes no decision; it only stops an unpinned project
// such as FROM python:3.12-slim from reading every context file on each run
// (~1 s per 2 GB, WDY-3216). A pinned-check error is returned as is.
func (builderHost *Builder) PinnedBuildInputHash(cwd, dockerfile, platform, backend string, buildArgs map[string]string, deployEnv []string) (hash string, pinned bool, err error) {
	pinned, err = builderHost.DockerfileBasesContentPinned(cwd, dockerfile)
	if err != nil || !pinned {
		return "", false, err
	}
	hash, err = builderHost.Hash(cwd, dockerfile, platform, backend, buildArgs, deployEnv)
	if err != nil {
		return "", true, err
	}
	return hash, true, nil
}

// DockerfileBasesContentPinned reports whether rebuilding this Dockerfile is
// independent of mutable registry tags. Persistent no-build skipping is only
// safe when every external base is scratch or digest-pinned; merely proving
// that the previously-built layers still exist on the device does not prove a
// mutable FROM tag still resolves to those layers.
//
// This intentionally accepts only a small, unambiguous subset of Dockerfile
// syntax. ARG-expanded bases and malformed/uncertain instructions fail closed
// to a normal build. Multi-stage references to an earlier named stage are safe.
func (builderHost *Builder) DockerfileBasesContentPinned(cwd, dockerfile string) (bool, error) {
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	dfPath, err := builderHost.ConfinedDockerfilePath(cwd, dockerfile)
	if err != nil {
		return false, err
	}
	f, err := os.Open(dfPath)
	if err != nil {
		return false, fmt.Errorf("reading Dockerfile base images: %w", err)
	}
	defer f.Close()

	var logical strings.Builder
	stages := make(map[string]struct{})
	foundFrom := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		continued := strings.HasSuffix(line, "\\")
		line = strings.TrimSpace(strings.TrimSuffix(line, "\\"))
		if logical.Len() > 0 {
			logical.WriteByte(' ')
		}
		logical.WriteString(line)
		if continued {
			continue
		}

		fields := strings.Fields(logical.String())
		logical.Reset()
		if len(fields) == 0 || !strings.EqualFold(fields[0], "FROM") {
			continue
		}
		foundFrom = true
		i := 1
		for i < len(fields) && strings.HasPrefix(fields[i], "--") {
			// FROM flags use --key=value. Reject split/unknown forms instead of
			// guessing which following token is the image reference.
			if !strings.Contains(fields[i], "=") {
				return false, nil
			}
			i++
		}
		if i >= len(fields) {
			return false, nil
		}
		base := fields[i]
		_, priorStage := stages[strings.ToLower(base)]
		if !strings.EqualFold(base, "scratch") && !priorStage {
			parsed, parseErr := reference.ParseAnyReference(base)
			if parseErr != nil {
				return false, nil
			}
			if _, pinned := parsed.(reference.Digested); !pinned {
				return false, nil
			}
		}

		if i+2 < len(fields) && strings.EqualFold(fields[i+1], "AS") {
			alias := strings.ToLower(fields[i+2])
			if alias == "" || strings.HasPrefix(alias, "$") {
				return false, nil
			}
			stages[alias] = struct{}{}
		} else if i+1 != len(fields) {
			return false, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("scanning Dockerfile base images: %w", err)
	}
	if logical.Len() != 0 {
		return false, nil
	}
	return foundFrom, nil
}

// DockerIgnore is a conservative .dockerignore matcher. It only excludes a path
// when a pattern confidently matches; negation (!) and patterns it cannot parse
// are ignored, which keeps the matcher safe (it can only under-exclude, leading
// to extra files in the hash and at worst an unnecessary rebuild).
type DockerIgnore struct {
	Patterns  []string
	negations []string // re-include patterns (lines starting with '!')
}

func LoadDockerIgnore(cwd string) *DockerIgnore {
	return loadDockerIgnoreFile(filepath.Join(cwd, ".dockerignore"))
}

// loadDockerIgnoreForBuild picks the ignore file BuildKit would use for this
// dockerfile: <dockerfile>.dockerignore when present, else the context's
// .dockerignore.
func loadDockerIgnoreForBuild(cwd, dockerfilePath string) *DockerIgnore {
	if dockerfilePath != "" {
		perDockerfile := dockerfilePath + ".dockerignore"
		if fi, err := os.Stat(perDockerfile); err == nil && fi.Mode().IsRegular() {
			return loadDockerIgnoreFile(perDockerfile)
		}
	}
	return LoadDockerIgnore(cwd)
}

func loadDockerIgnoreFile(path string) *DockerIgnore {
	di := &DockerIgnore{}
	f, err := os.Open(path)
	if err != nil {
		return di
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negate := strings.HasPrefix(line, "!")
		line = strings.TrimPrefix(line, "!")
		line = strings.TrimPrefix(line, "/")
		line = strings.TrimSuffix(line, "/")
		if line == "" {
			continue
		}
		if negate {
			di.negations = append(di.negations, line)
		} else {
			di.Patterns = append(di.Patterns, line)
		}
	}
	// A scan error just yields a partial pattern set; the matcher stays safe
	// (fewer exclusions → more files hashed → at worst an unnecessary rebuild).
	_ = sc.Err()
	return di
}

// Matches reports whether rel (a forward-slash relative path; directories carry
// a trailing slash) is excluded. A path matching any negation pattern is always
// kept (hashed): negations re-include files, so honoring them as "force include"
// keeps the matcher safe — it can only over-hash, never under-detect a change.
func (di *DockerIgnore) Matches(rel string) bool {
	clean := strings.TrimSuffix(rel, "/")
	isDir := strings.HasSuffix(rel, "/")
	for _, neg := range di.negations {
		if matchIgnorePattern(neg, clean) {
			return false
		}
		// A directory with a re-included descendant must stay walkable: with
		// "*" + "!src/app.py", skipping src/ wholesale would hide the allowlisted
		// file's changes (the unsafe direction — a missed change, not an extra
		// rebuild).
		if isDir && strings.HasPrefix(neg, clean+"/") {
			return false
		}
	}
	for _, pat := range di.Patterns {
		if matchIgnorePattern(pat, clean) {
			return true
		}
	}
	return false
}

// matchIgnorePattern reports whether a single (already sign/slash-trimmed)
// pattern matches the cleaned relative path.
func matchIgnorePattern(pat, clean string) bool {
	// Exact path or directory-prefix match.
	if clean == pat || strings.HasPrefix(clean, pat+"/") {
		return true
	}
	// Glob against the full relative path.
	if ok, err := path.Match(pat, clean); err == nil && ok {
		return true
	}
	// Glob against the basename for patterns without a separator (e.g. *.pyc).
	if !strings.Contains(pat, "/") {
		if ok, err := path.Match(pat, path.Base(clean)); err == nil && ok {
			return true
		}
	}
	return false
}
