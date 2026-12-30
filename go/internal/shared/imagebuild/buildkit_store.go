package imagebuild

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

const WendyBuildkitHostEnv = "WENDY_BUILDKIT_HOST"

var (
	WendyRuntimeCacheDir         = config.CacheDir
	ManagedBuildkitSocketPresent = func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && info.Mode()&os.ModeSocket != 0
	}
)

// LocalBuildkitCommandContext is a seam for the local image-store build. It is
// deliberately separate from the agent's buildctl seam: this command runs on
// the developer host and will eventually target the Wendy-managed build VM.
var LocalBuildkitCommandContext = exec.CommandContext

// managedBuildkitAddress discovers the socket exposed by Wendy's optional local
// build service. The desktop app owns lifecycle; the CLI only consumes its stable
// endpoint after the user starts it.
func managedBuildkitAddress() string {
	cacheDir, err := WendyRuntimeCacheDir()
	if err != nil {
		return ""
	}
	socket := filepath.Join(cacheDir, "runtime", "buildkitd.sock")
	if !ManagedBuildkitSocketPresent(socket) {
		return ""
	}
	return "unix://" + socket
}

// BuildkitCommandArgs prepends an explicit or auto-discovered Wendy endpoint.
// WENDY_BUILDKIT_HOST wins; BUILDKIT_HOST remains supported natively by
// buildctl; otherwise a running Wendy build service is discovered from its
// stable cache socket. With none of those configured, buildctl retains its
// standard local-daemon default.
func BuildkitCommandArgs(args []string) ([]string, error) {
	addr := strings.TrimSpace(os.Getenv(WendyBuildkitHostEnv))
	buildkitHost := strings.TrimSpace(os.Getenv("BUILDKIT_HOST"))
	if addr == "" && buildkitHost == "" {
		addr = managedBuildkitAddress()
	}
	if addr == "" {
		// buildctl consumes BUILDKIT_HOST itself and otherwise uses its normal
		// local-daemon endpoint. Wendy discovery must not make either path fail.
		return args, nil
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, "--addr", addr)
	return append(out, args...), nil
}
