package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

var cliBuilder = func() *imagebuild.Builder {
	b := imagebuild.New()
	b.Dial = cliDial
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
