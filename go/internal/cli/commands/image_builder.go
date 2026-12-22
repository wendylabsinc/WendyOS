package commands

import (
	"fmt"
	"os"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

var cliBuilder = func() *imagebuild.Builder {
	b := imagebuild.New()
	b.Dial = cliDial
	b.PhaseTimer = phaseTimer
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
