package imagebuild

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// StagefileBackendDockerfileValue and StagefileBackendLLBValue are the two
// recognized Stagefile backends.
const (
	StagefileBackendDockerfileValue = "dockerfile"
	StagefileBackendLLBValue        = "llb"
)

// StagefileBackendEnvVar supplies the default when no backend is selected.
const StagefileBackendEnvVar = "WENDY_STAGEFILE_BACKEND"

type stagefileBackendContextKey struct{}

// WithStagefileBackend carries an explicit selection through the existing
// build pipeline without adding a backend argument to every deploy helper.
// Environment selection remains lazy so tests can exercise it independently.
func WithStagefileBackend(ctx context.Context, value string) context.Context {
	return context.WithValue(ctx, stagefileBackendContextKey{}, value)
}

func StagefileBackendFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	value, _ := ctx.Value(stagefileBackendContextKey{}).(string)
	return value
}

// ResolvedStagefileBackend returns the raw selected backend string — the
// explicit value carried in ctx, else WENDY_STAGEFILE_BACKEND, else "" —
// mirroring the flag-then-env order stagefileBackendLLB resolves. Build
// fingerprints hash this so switching backends with no source change still
// forces a rebuild instead of reusing the other backend's layout.
func ResolvedStagefileBackend(ctx context.Context) string {
	value := strings.TrimSpace(StagefileBackendFromContext(ctx))
	if value == "" {
		value = strings.TrimSpace(os.Getenv(StagefileBackendEnvVar))
	}
	return value
}

// StagefileBackendLLB selects an explicit backend first, then the environment,
// defaulting to Dockerfile. Reject incompatible or unknown selections before
// invoking a builder. Apple Container cannot solve BuildKit definitions.
func StagefileBackendLLB(requested, builder string) (bool, error) {
	source := "Stagefile backend"
	value := strings.TrimSpace(requested)
	if value == "" {
		source = StagefileBackendEnvVar
		value = strings.TrimSpace(os.Getenv(StagefileBackendEnvVar))
	}
	if value == "" {
		return false, nil
	}

	var useLLB bool
	switch strings.ToLower(value) {
	case StagefileBackendDockerfileValue:
		useLLB = false
	case StagefileBackendLLBValue:
		useLLB = true
	default:
		return false, fmt.Errorf(
			"invalid value %q for %s: must be %q or %q",
			value, source, StagefileBackendDockerfileValue, StagefileBackendLLBValue,
		)
	}

	if useLLB && builder == ImageBuilderAppleContainer {
		return false, fmt.Errorf(
			"Stagefile backend %s is incompatible with %s: Apple Container has no BuildKit daemon to solve an LLB definition", StagefileBackendLLBValue, ImageBuilderAppleContainer,
		)
	}
	return useLLB, nil
}
