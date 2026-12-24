// Package imagebuild builds and pushes container images to an authenticated agent.
package imagebuild

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/buildpreflight"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
)

// Builder supplies host policy for a build. Use New and configure the hooks
// before starting any concurrent builds. The host owns credentials and output.
// Use one Builder per invocation, or WithStagefileBuild and ForBuild when
// reusing a configured host across independent builds.
type Builder struct {
	stagefileHost  *Builder
	stagefilePlans *sync.Map

	// PhaseTimer optionally supplies a fresh timer for each build operation.
	PhaseTimer func() func(label string)
	// Hosts can add application-specific advice without changing build policy.
	OperationName                   string
	AppleFallback                   func(io.Writer, error)
	RegistryAuthHint, BuildFileHint string
	Dial                            *agentdial.Dialer
	Certificate                     func() *config.CertificateInfo
	Log, Notice                     func(string, ...any)
	Select                          func([]projectinput.BuildOption, string) (*projectinput.BuildOption, error)
	Interactive                     func() bool
	EnsureDocker, CheckApple        func(context.Context) error
	Normalize, Resolve              func(string) (string, error)
	InputError                      func(error) error
	Hash                            func(string, string, string, string, map[string]string, []string) (string, error)
	ExportBuilder                   func(context.Context, io.Writer) (string, error)
	Export                          func(context.Context, string, []string, []string, io.Writer, io.Writer) error
}

// New returns a headless builder. Registry authentication uses the verified
// connection's certificate unless the caller supplies a fallback.
func New() *Builder {
	discard := func(string, ...any) {}
	b := &Builder{
		stagefilePlans: new(sync.Map),
		Dial:           agentdial.New(), Certificate: func() *config.CertificateInfo { return nil },
		Log: discard, Notice: discard, Interactive: func() bool { return false },
		Select: func([]projectinput.BuildOption, string) (*projectinput.BuildOption, error) {
			return nil, errors.New("a build file must be selected")
		},
		EnsureDocker: buildpreflight.EnsureDocker, CheckApple: buildpreflight.DefaultApple().Check,
		Normalize: buildpreflight.NormalizeBuilder, Resolve: buildpreflight.ResolveBuilder,
		InputError:       func(e error) error { return e },
		Export:           runExport,
		OperationName:    "build",
		AppleFallback:    LogAppleContainerFallback,
		RegistryAuthHint: "Provide a client certificate for this device.",
		BuildFileHint:    "Select a build file explicitly to override this choice.",
	}
	b.stagefileHost = b
	b.Hash = b.ComputeBuildInputHash
	b.ExportBuilder = b.EnsureOCIExportBuilder
	return b
}

var (
	ErrRegistryAuth   = errors.New("registry authentication required")
	ErrBuildFailed    = errors.New("build failed")
	ErrTransferFailed = errors.New("transfer failed")
)

type buildError struct{ category, cause error }

func (e *buildError) Error() string        { return e.cause.Error() }
func (e *buildError) Unwrap() error        { return e.cause }
func (e *buildError) Is(target error) bool { return target == e.category }
func classify(category, cause error) error {
	if cause == nil {
		return nil
	}
	return &buildError{category, cause}
}
func failuref(category error, format string, args ...any) error {
	return classify(category, fmt.Errorf(format, args...))
}

func (b *Builder) phaseTimer() func(string) {
	if b.PhaseTimer != nil {
		return b.PhaseTimer()
	}
	return func(string) {}
}
