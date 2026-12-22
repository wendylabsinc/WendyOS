package commands

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

var cliBuilder = func() *imagebuild.Builder {
	b := imagebuild.New()
	b.Dial = cliDial
	b.PhaseTimer = phaseTimer
	b.OperationName = "wendy run"
	b.RegistryAuthHint = "Run 'wendy auth login' to obtain client certificates before deploying"
	b.BuildFileHint = "Use --dockerfile to select explicitly."
	b.AppleFallback = logAppleContainerFallback
	b.Certificate = loadCLICert
	b.Log, b.Notice = cliLogln, cliNotice
	b.Select = pickBuildOptionWithTitle
	b.Interactive = func() bool { return buildProgressInteractive() }
	b.EnsureDocker = ensureDockerDaemon
	b.CheckApple = checkAppleContainerBuilder
	b.Normalize, b.Resolve = normalizeImageBuilder, resolveOCIExportBuilder
	b.InputError = projectInputError
	return b
}()

// phaseTimer returns a closure that logs the elapsed time since the previous
// call to stderr, but only when WENDY_TIMING is set. It is a lightweight
// diagnostic for finding where wall-clock time goes in the deploy path.
func phaseTimer() func(label string) {
	if os.Getenv("WENDY_TIMING") == "" {
		return func(string) {}
	}
	last := time.Now()
	return func(label string) {
		now := time.Now()
		fmt.Fprintf(terminaloutput.Stderr, "[timing] %-26s %s\n", label, now.Sub(last).Round(time.Millisecond))
		last = now
	}
}

func logAppleContainerFallback(w io.Writer, _ error) {
	fmt.Fprintln(w, "[WARN] Apple Container unavailable or failed; falling back to Docker. Use --builder apple-container to require Apple Container.")
}

func stagefileBackendLLB(value, builder string) (bool, error) {
	llb, err := imagebuild.StagefileBackendLLB(value, builder)
	if err != nil && strings.TrimSpace(value) != "" {
		return false, fmt.Errorf("--stagefile-backend: %w", err)
	}
	return llb, err
}

func buildxInstallSteps() []string {
	return []string{
		"Install the Docker Buildx plugin: https://docs.docker.com/go/buildx/ (Docker Desktop, OrbStack and Rancher Desktop include it).",
		"Check it with `docker buildx version`, then run again.",
	}
}
