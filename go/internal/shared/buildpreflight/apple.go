package buildpreflight

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprocess"
)

// Apple holds host probes and optional startup callbacks for Apple Container.
type Apple struct {
	GOOS, GOARCH               string
	LookPath                   func(string) (string, error)
	CommandContext             func(context.Context, string, ...string) *exec.Cmd
	Confirm                    func() bool
	Starting, Started          func()
	StartTimeout, PollInterval time.Duration
}

// DefaultApple uses the local container CLI without prompting or logging.
func DefaultApple() Apple {
	return Apple{
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		LookPath:       exec.LookPath,
		CommandContext: exec.CommandContext,
		StartTimeout:   60 * time.Second,
		PollInterval:   2 * time.Second,
	}
}

// EnsureApple starts Apple Container for explicit apple-container builds.
func EnsureApple(ctx context.Context, builder string) error {
	return DefaultApple().ForBuilder(ctx, builder)
}

func safeCommandOutputSummary(out []byte, max int) string {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 && len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// CLIAvailable checks only the tool, without contacting or starting its service.
func (a Apple) CLIAvailable(ctx context.Context) bool { return a.checkCLI(ctx) == nil }

// Check verifies the CLI and the running system without starting anything.
func (a Apple) Check(ctx context.Context) error {
	if err := a.checkCLI(ctx); err != nil {
		return err
	}
	return a.status(ctx)
}

// checkCLI verifies the host can run the Apple Container CLI:
// Apple silicon, the `container` binary on PATH, and a usable `--version`.
func (a Apple) checkCLI(ctx context.Context) error {
	if !AutoApple(a.GOOS, a.GOARCH) {
		return unavailablef("Apple Container builder requires an Apple silicon Mac")
	}
	if _, err := a.LookPath("container"); err != nil {
		return unavailablef("container CLI is not installed or not in PATH")
	}
	if err := buildprocess.Run(ctx, a.CommandContext(ctx, "container", "--version")); err != nil {
		return unavailablef("container CLI is not usable: %w", err)
	}
	return nil
}

// status reports whether the Apple Container system
// (apiserver) is running, returning a descriptive error when it is not.
func (a Apple) status(ctx context.Context) error {
	cmd := a.CommandContext(ctx, "container", "system", "status")
	if out, err := buildprocess.CombinedOutput(ctx, cmd); err != nil {
		msg := safeCommandOutputSummary(out, 256)
		if msg != "" {
			msg = ": " + msg
		}
		return unavailablef("Apple Container system is not running%s. Run 'container system start' and try again: %w", msg, err)
	}
	return nil
}

// Ensure starts a stopped system unless an optional caller vetoes startup.
func (a Apple) Ensure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.checkCLI(ctx); err != nil {
		return err
	}
	if a.status(ctx) == nil {
		return nil
	}

	if a.Confirm != nil && !a.Confirm() {
		return a.status(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.Starting != nil {
		a.Starting()
	}
	startCmd := a.CommandContext(ctx, "container", "system", "start", "--timeout", "60")
	startOut, startErr := buildprocess.CombinedOutput(ctx, startCmd)

	deadline := time.Now().Add(a.StartTimeout)
	for {
		if a.status(ctx) == nil {
			if a.Started != nil {
				a.Started()
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(a.PollInterval):
		}
	}

	msg := safeCommandOutputSummary(startOut, 256)
	if msg != "" {
		msg = ": " + msg
	}
	if startErr != nil {
		return unavailablef("could not start Apple Container system%s: %w", msg, startErr)
	}
	return unavailablef("Apple Container system did not become ready within %s%s; run 'container system start' manually and check 'container system status'", a.StartTimeout, msg)
}

// ForBuilder starts Apple Container only if selected explicitly. Automatic
// builds can call Ensure at the point where they decide to try Apple first.
func (a Apple) ForBuilder(ctx context.Context, builder string) error {
	if !Explicit(builder) {
		return nil
	}
	normalized, err := NormalizeBuilder(builder)
	if err != nil {
		return err
	}
	if normalized != AppleBuilder {
		return nil
	}
	return a.Ensure(ctx)
}
