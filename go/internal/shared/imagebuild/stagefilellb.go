package imagebuild

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	stagefilesolve "github.com/wendylabsinc/wendy/go/internal/stagefile/solve"
)

type stagefileLLBPlan struct {
	Source  string
	Options []stagefile.Option
}

type stagefileBuildKey struct{}

// WithStagefileBuild starts an independent invocation on a long-lived host.
// Pass this context through preparation, fallback checks and the final solve.
func WithStagefileBuild(ctx context.Context) context.Context {
	return context.WithValue(ctx, stagefileBuildKey{}, new(sync.Map))
}

// ForBuild scopes filename-only preparation methods to the same invocation
// that DirectStagefileLLBPlan will use. Each host has its own set of plans.
func (b *Builder) ForBuild(ctx context.Context) *Builder {
	if ctx == nil {
		return b
	}
	scope, _ := ctx.Value(stagefileBuildKey{}).(*sync.Map)
	if scope == nil || b.stagefilePlans == scope {
		return b
	}
	scoped := *b
	scoped.stagefilePlans = scope
	return &scoped
}

type stagefilePlanKey struct {
	host *Builder
	path string
}

func (b *Builder) planKey(dir, generated string) stagefilePlanKey {
	return stagefilePlanKey{b.stagefileHost, generatedPathKey(dir, generated)}
}

// The canonical Dockerfile, its allowlist and the source lockfile share a
// publication path. Serialize writers to that path without retaining any
// project state or blocking unrelated projects during a download.
var stagefileWriters sync.Map

func lockGeneratedFiles(dir, generated string) func() {
	key := generatedPathKey(dir, generated)
	done := make(chan struct{})
	for {
		active, loaded := stagefileWriters.LoadOrStore(key, done)
		if !loaded {
			return func() { stagefileWriters.Delete(key); close(done) }
		}
		<-active.(chan struct{})
	}
}

func generatedPathKey(dir, generated string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	return abs + "\x00" + generated
}

// RememberStagefileLLBPlan preserves the exact compiler inputs that produced a
// generated Dockerfile. The lower build layers historically receive only that
// filename; retaining the plan lets the direct backend honor variants, GPU
// targets, --debug, ROS 2 framework options, and download progress unchanged.
func (b *Builder) RememberStagefileLLBPlan(dir, generated, source string, opts []stagefile.Option) {
	b.stagefilePlans.Store(b.planKey(dir, generated), stagefileLLBPlan{
		Source: source, Options: append([]stagefile.Option(nil), opts...),
	})
}

func (builderHost *Builder) DirectStagefileLLBPlan(ctx context.Context, dir, dockerfile, builder string) (stagefileLLBPlan, bool, error) {
	source, stagefileGenerated := StagefileSourceForGenerated(dockerfile)
	if !stagefileGenerated {
		return stagefileLLBPlan{}, false, nil
	}
	normalized, err := builderHost.Normalize(builder)
	if err != nil {
		return stagefileLLBPlan{}, false, err
	}
	useLLB, err := StagefileBackendLLB(StagefileBackendFromContext(ctx), normalized)
	if err != nil || !useLLB {
		return stagefileLLBPlan{}, false, err
	}
	if value, ok := builderHost.ForBuild(ctx).stagefilePlans.Load(builderHost.planKey(dir, dockerfile)); ok {
		plan := value.(stagefileLLBPlan)
		plan.Options = append([]stagefile.Option(nil), plan.Options...)
		return plan, true, nil
	}
	// No plan was recorded for this generated file. A remembered plan is the
	// only reliable signal that a Stagefile was compiled for this invocation:
	// stagefileSourceForGenerated maps any Dockerfile.generated name to a
	// Stagefile name, but a hand-written Dockerfile that received a safe optimize
	// fix is also written to Dockerfile.generated and has no such source. If the
	// mapped source is absent, this is not a Stagefile build — fall through to
	// the Dockerfile path rather than compiling a file that does not exist (F11).
	if _, statErr := os.Stat(filepath.Join(dir, source)); statErr != nil {
		return stagefileLLBPlan{}, false, nil
	}
	// The source exists but no plan was recorded, so the invocation's variant,
	// GPU target, --debug and ROS 2 options are unrecoverable. Refuse rather
	// than silently rebuild from the source with its declared defaults (F14).
	return stagefileLLBPlan{}, false, fmt.Errorf(
		"cannot build %s with the direct LLB backend: no compiler plan was recorded for %s, so options such as --gpu and --debug would be silently dropped; build without pointing --dockerfile at the generated file, or use --stagefile-backend=dockerfile",
		dockerfile, source)
}

func (builderHost *Builder) directStagefileLLBAddress(ctx context.Context, builder string, progress io.Writer) (string, error) {
	normalized, err := builderHost.Resolve(builder)
	if err != nil {
		return "", err
	}
	// An explicit BUILDKIT_HOST points at a daemon the caller manages; use it
	// verbatim for either builder.
	if strings.TrimSpace(os.Getenv("BUILDKIT_HOST")) != "" {
		return stagefilesolve.Address(ctx)
	}
	if normalized != ImageBuilderDocker && normalized != ImageBuilderBuildkit {
		return "", fmt.Errorf("direct Stagefile LLB builds require docker or buildkit, got %q", normalized)
	}
	// Off-device, buildx's BuildKit daemon lives in a docker-managed container
	// the CLI must create before dialing it. This is true for --builder=buildkit
	// too: without the bootstrap its first use dialed a builder nobody created
	// and failed with the wrapped "may not have been created yet" error (F16).
	// On-device there is no docker to reach the container through, so Address
	// resolves the buildkitd socket directly with nothing to bootstrap.
	if _, dockerErr := exec.LookPath("docker"); dockerErr != nil {
		return stagefilesolve.Address(ctx)
	}
	// Match the Dockerfile OCI path's cross-process setup serialization. The
	// lock is released before solving, so independent builds still overlap once
	// the shared daemon is known to be running.
	releaseLock, err := BuildLock.Acquire(ctx, progress)
	if err != nil {
		return "", err
	}
	builderName, err := builderHost.EnsureOCIExportBuilder(ctx, progress)
	releaseLock()
	if err != nil {
		return "", err
	}
	return stagefilesolve.AddressForBuildxBuilder(ctx, builderName)
}

func (plan stagefileLLBPlan) compile(dir, platform string) (*stagefile.LLBBuild, error) {
	generated, _ := GeneratedBuildFileFor(plan.Source)
	defer lockGeneratedFiles(dir, generated)()
	return stagefile.CompileToLLB(dir, platform, plan.Options...)
}

func (builderHost *Builder) SolveStagefileLLB(ctx context.Context, dir, platform, builder string, plan stagefileLLBPlan, output stagefilesolve.Output, progress io.Writer) error {
	compiled, err := plan.compile(dir, platform)
	if err != nil {
		return fmt.Errorf("compiling %s to LLB: %w", plan.Source, err)
	}
	addr, err := builderHost.directStagefileLLBAddress(ctx, builder, progress)
	if err != nil {
		return err
	}
	if err := stagefilesolve.Run(ctx, addr, stagefilesolve.Request{
		Def: compiled.Definition, Config: compiled.Config, BaseConfig: compiled.BaseConfig,
		Platform: platform, ContextDir: dir, Output: output, Progress: progress,
	}); err != nil {
		return err
	}
	return nil
}

func (builderHost *Builder) maybeBuildStagefileLLBToOCI(ctx context.Context, dir, dockerfile, platform, builder, tarPath, layoutDir string, progress io.Writer) (bool, error) {
	plan, ok, err := builderHost.DirectStagefileLLBPlan(ctx, dir, dockerfile, builder)
	if err != nil || !ok {
		return ok, err
	}
	output := stagefilesolve.Output{OCILayoutPath: tarPath, OCILayoutDir: layoutDir}
	if err := builderHost.SolveStagefileLLB(ctx, dir, platform, builder, plan, output, progress); err != nil {
		return true, &ImageBuildFailedError{err}
	}
	return true, nil
}
