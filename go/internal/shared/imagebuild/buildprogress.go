package imagebuild

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
)

// buildxRawJSONMinor is the buildx minor version that introduced
// --progress=rawjson (v0.13.0).
const buildxRawJSONMinor = 13

var (
	buildxProgressModeOnce sync.Once
	buildxProgressModeVal  string
	buildxVersionRe        = regexp.MustCompile(`\bv(\d+)\.(\d+)\.`)
)

// BuildxProgressMode picks the progress format to ask buildx for.
//
// rawjson (buildx >= 0.13) reports exact per-vertex byte counters and identifies
// vertices by digest, which is what makes download rate and percentage honest
// rather than re-parsed from formatted text. plain is the fallback, and is all
// the Apple Container CLI speaks. tui.BuildParser accepts either format and
// detects it per line, so a wrong guess here costs detail, not correctness.
//
// WENDY_BUILD_PROGRESS overrides the probe for debugging.
func BuildxProgressMode(ctx context.Context) string {
	buildxProgressModeOnce.Do(func() {
		buildxProgressModeVal = DetectBuildxProgressMode(ctx)
	})
	return buildxProgressModeVal
}

func DetectBuildxProgressMode(ctx context.Context) string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WENDY_BUILD_PROGRESS"))) {
	case "plain":
		return "plain"
	case "rawjson":
		return "rawjson"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := buildprocess.Output(probeCtx, exec.CommandContext(probeCtx, "docker", "buildx", "version"))
	if err != nil {
		return "plain"
	}
	m := buildxVersionRe.FindSubmatch(out)
	if m == nil {
		return "plain"
	}
	major, err1 := strconv.Atoi(string(m[1]))
	minor, err2 := strconv.Atoi(string(m[2]))
	if err1 != nil || err2 != nil {
		return "plain"
	}
	if major > 0 || minor >= buildxRawJSONMinor {
		return "rawjson"
	}
	return "plain"
}
