// Package commands - the CLI update reminder.
package commands

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/analytics"
	"github.com/wendylabsinc/wendy/go/internal/shared/cliupdate"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/pluginmode"
	"github.com/wendylabsinc/wendy/go/internal/shared/version"
)

var confirmCLIUpdate = func(cmd *cobra.Command, latest string) (bool, error) {
	return tui.PromptCLIUpdate(version.Version, latest, tea.WithContext(cmd.Context()), tea.WithInput(cmd.InOrStdin()), tea.WithOutput(cmd.ErrOrStderr()))
}
var applyCLIUpdate = performCLIUpdate
var detectCLIUpdate = cliupdate.Detect

type cliUpdateNoticeEligible struct{}
type postCommandFirstRun struct{}

// FinishInvocation offers optional guidance after the command's outcome has
// been recorded. Call it before closing analytics so update events still flush.
// Its prompts and updates never change the original command's result.
func FinishInvocation(cmd *cobra.Command, err error) {
	if cmd == nil {
		return
	}
	if err != nil {
		var reported *ReportedExitError
		if !errors.As(err, &reported) {
			NotifyCLIUpdateAfterFailure(cmd)
		}
		return
	}
	ctx := cmd.Context()
	if ctx == nil || runsAsForeignUser() {
		return
	}
	// Presence means the successful command ran the normal post-run hook.
	// Help, validation failures, and commands with their own hook stay exempt.
	firstRun, eligible := ctx.Value(postCommandFirstRun{}).(bool)
	if !eligible {
		return
	}
	var updateShown bool
	if ctx.Value(cliUpdateNoticeEligible{}) == true {
		waitCLIUpdateCheck(ctx)
		var updateErr error
		updateShown, updateErr = notifyCLIUpdate(cmd)
		if updateErr != nil {
			cmd.PrintErrf("CLI update did not complete: %v\nYour command completed successfully. Retry with `wendy update`.\n", updateErr)
		}
	}
	maybePromptInstallCompletions(cmd, firstRun, updateShown)
}

func backgroundCLIUpdatesDisabled() bool {
	return cliupdate.BackgroundChecksDisabled()
}

// notifyCLIUpdate is best effort. The caller must preserve the outcome of the
// command that finished, even when a separately accepted update fails.
// Documentation output (`wendy docs`) stays non-blocking so reading docs in a
// terminal or PTY never opens an interactive modal over the printed text.
func notifyCLIUpdate(cmd *cobra.Command) (bool, error) {
	allowPrompt := cmd == nil || cmd.CommandPath() != "wendy docs"
	return showCLIUpdateNotice(cmd, allowPrompt)
}

func showCLIUpdateNotice(cmd *cobra.Command, allowPrompt bool) (bool, error) {
	if jsonOutput || backgroundCLIUpdatesDisabled() || runsAsForeignUser() || version.IsDev(version.Version) {
		return false, nil
	}
	current, err := config.Load()
	if err != nil {
		return false, nil
	}
	channel := cliupdate.RunningChannel()
	cfg, err := current.LoadCLIUpdates(channel)
	if err != nil {
		return false, nil
	}
	latest := cfg.LatestCLIRelease
	if latest == "" {
		latest = cfg.AvailableCLIUpdate
	}
	if !validCLIReleaseTag(latest) || version.CompareVersions(latest, version.Version) <= 0 {
		return false, nil
	}

	// wendy update recognizes no updater for a CLI the Wendy plugin's
	// launcher installed, so that CLI gets advice and no update popup (see
	// cliupdate.PluginAdvice).
	managed := pluginManagedCLI()
	now := time.Now()
	// A person is reading this terminal, whether or not the popup can open.
	atTerminal := isInteractiveTerminal()
	interactive := allowPrompt && atTerminal && !managed
	// "Ask again later" snoozes the plain notice in that terminal too.
	if atTerminal && timestampWithin(cfg.CLIUpdatePromptedAt, cliUpdateCheckInterval, now) {
		return false, nil
	}
	if !interactive && !cliUpdateNoticeDue(cfg, latest, atTerminal, now) {
		return false, nil
	}
	method := "unknown"
	if interactive {
		// The long wait once a day: after the plain notice has told this
		// person, a package manager that is still slow must not hold up
		// every later command.
		wait := cliUpdateDetectWait
		if !cliUpdateNoticeDue(cfg, latest, atTerminal, now) {
			wait = cliUpdateExitWait
		}
		detectCtx, cancelDetect := context.WithTimeout(cmd.Context(), wait)
		plan, detectErr := detectCLIUpdate(detectCtx)
		cancelDetect()
		if detectErr != nil {
			interactive = false
		}
		// Avoid offering a cached target from another channel.
		if detectErr == nil && plan.Channel != channel {
			return false, nil
		}
		if detectErr == nil {
			method = plan.Method
		}
		if !plan.Supported {
			interactive = false
		}
	}
	if !interactive && !cliUpdateNoticeDue(cfg, latest, atTerminal, now) {
		return false, nil
	}
	advice := "Update with: " + cliupdate.Command(runtime.GOOS)
	if managed {
		advice = cliupdate.PluginAdvice(runtime.GOOS)
	}
	if channel == "nightly" {
		cmd.PrintErrf("\nA new Wendy CLI nightly is available: %s (you have %s)\n%s\n", latest, version.Version, advice)
	} else {
		cmd.PrintErrf("\nA new version of the Wendy CLI is available: %s (you have %s)\n%s\n", latest, version.Version, advice)
	}
	trackCLIUpdate(cmd, "cli_update_offered", "completed", "", method)
	if !interactive {
		_ = updateCLIState(cmd.Context(), channel, func(cfg *config.CLIUpdateCache) {
			cfg.CLIUpdateNoticeShown = latest
			cfg.CLIUpdateNoticeShownAt = now.UTC().Format(time.RFC3339)
		})
		return true, nil
	}
	confirmed, promptErr := confirmCLIUpdate(cmd, latest)
	if promptDismissed(promptErr) {
		// Closing or interrupting the dialog is not an answer. Offer it again
		// next time rather than snoozing for a day.
		trackCLIUpdate(cmd, "cli_update_dismissed", "cancelled", "user_cancelled", method)
		return true, nil
	}
	if promptErr != nil || !confirmed {
		// A dialog that cannot open would fail again after every command, so
		// snooze it like a deferral: the notice above already showed the command.
		_ = updateCLIState(cmd.Context(), channel, func(cfg *config.CLIUpdateCache) {
			cfg.CLIUpdatePromptVersion = latest
			cfg.CLIUpdatePromptedAt = time.Now().UTC().Format(time.RFC3339)
		})
		if promptErr != nil {
			trackCLIUpdate(cmd, "cli_update_dismissed", "failed", "other", method)
			return true, nil
		}
		trackCLIUpdate(cmd, "cli_update_deferred", "cancelled", "user_cancelled", method)
		cmd.PrintErrln("Remind you tomorrow. Run `wendy update` whenever you are ready.")
		return true, nil
	}
	return true, applyCLIUpdate(cmd, latest)
}

// cliUpdateNoticeDue reports whether the plain notice about latest is due.
// Scripts and agents get it once per release. A person at a
// terminal gets it again each day until they update: one line per release is
// easy to miss, and nothing else tells them when the popup cannot open.
func cliUpdateNoticeDue(cfg *config.CLIUpdateCache, latest string, atTerminal bool, now time.Time) bool {
	if cfg.CLIUpdateNoticeShown != latest {
		return true
	}
	return atTerminal && !timestampWithin(cfg.CLIUpdateNoticeShownAt, cliUpdateCheckInterval, now)
}

// promptDismissed reports a user who closed or interrupted the update dialog,
// as opposed to a dialog that could not run.
func promptDismissed(err error) bool {
	return errors.Is(err, tui.ErrCancelled) || errors.Is(err, tea.ErrInterrupted) || errors.Is(err, context.Canceled)
}

// Failed commands do not run Cobra's post-run hook. Give them the same cached
// guidance without opening a prompt over the original error or cancellation.
func NotifyCLIUpdateAfterFailure(cmd *cobra.Command) {
	if cmd == nil || cmd.Context() == nil || cmd.Context().Value(cliUpdateNoticeEligible{}) != true {
		return
	}
	// Piped cache listings default to text on success, but errors may still
	// be JSON on stderr. Keep that error envelope independently parseable.
	if !cmd.Flags().Changed("json") && JSONErrorsRequested(cmd, nil) {
		return
	}
	waitCLIUpdateCheck(cmd.Context())
	_, _ = showCLIUpdateNotice(cmd, false)
}

func updateCLIState(ctx context.Context, channel string, change func(*config.CLIUpdateCache)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if channel == "nightly" {
		return config.UpdateNightlyCLIUpdates(ctx, change)
	}
	unlock, err := cloudaccess.AcquireAuthRefreshLock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	deadline, _ := ctx.Deadline()
	return config.UpdateWithTimeout(time.Until(deadline), func(cfg *config.Config) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		change(&cfg.CLIUpdateCache)
		return true, nil
	})
}

func recordVerifiedCLIUpdate(channel, verifiedVersion string) error {
	if runsAsForeignUser() {
		return nil
	}
	return updateCLIState(context.Background(), channel, func(cfg *config.CLIUpdateCache) {
		if channel == "nightly" {
			verifiedVersion = strings.TrimSuffix(verifiedVersion, "-nightly")
		}
		// This is verified on-disk evidence, not merely a successful installer
		// exit. Older MCP processes still need to compare against it.
		if validCLIReleaseTag(verifiedVersion) && version.CompareVersions(verifiedVersion, cfg.LatestCLIRelease) > 0 {
			cfg.LatestCLIRelease = verifiedVersion
		}
		if version.CompareVersions(cfg.AvailableCLIUpdate, verifiedVersion) <= 0 {
			cfg.AvailableCLIUpdate = ""
		}
	})
}

func trackCLIUpdate(cmd *cobra.Command, event, outcome, errorClass, method string) {
	switch method {
	case "apt", "rpm", "pacman":
		method = "package_manager"
	}
	analytics.TrackStage(cmd.Context(), event, "wendy update", outcome, errorClass, map[string]string{
		"stage": "cli_update", "install_method": method,
	})
}

// cliExecutable is os.Executable; a variable so tests can pose as a
// plugin-managed install.
var cliExecutable = os.Executable

// pluginManagedCLI reports whether this binary is one the Wendy plugin's
// launcher installed under the wendy config directory.
func pluginManagedCLI() bool {
	exe, err := cliExecutable()
	if err != nil {
		return false
	}
	dir, err := config.ConfigDir()
	return err == nil && pluginmode.ManagedInstall(exe, dir)
}
