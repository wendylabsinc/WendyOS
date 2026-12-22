package commands

import (
	"errors"
	"fmt"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// The identity checks themselves (device_pin.go, dial_target.go) always
// refuse a changed identity. Only a command's front door, with a person at a
// terminal, may ask whether to trust it (owner ruling 2026-11-13: "Treat it
// SSH style and ask for confirmation").

var confirmChangedIdentityFn = func() (bool, error) {
	return tui.ConfirmDefaultNo("Trust the device answering now and connect?", tea.WithOutput(os.Stderr))
}

// acceptChangedIdentity answers a changed device identity the way SSH answers a
// changed host key: explain, ask, default no. retry reports that the user
// accepted and the new identity is saved, so the caller connects again once;
// otherwise err is what the caller returns. Without a terminal it never
// accepts: the refusal already says to run the command once interactively.
func acceptChangedIdentity(err error, nonInteractive bool) (retry bool, _ error) {
	diagnostic, accept := confirmableIdentityChange(err)
	if accept == nil {
		return false, err
	}
	if nonInteractive || jsonOutput || !isInteractiveTerminal() {
		return false, err
	}
	fmt.Fprintln(os.Stderr, diagnostic.ChangedIdentityWarning(pinStyle))
	accepted, promptErr := confirmChangedIdentityFn()
	if errors.Is(promptErr, tui.ErrCancelled) || (promptErr == nil && !accepted) {
		return false, fmt.Errorf("%w: the saved identity for %q was kept", ErrUserCancelled, diagnostic.Hostname)
	}
	if promptErr != nil {
		return false, promptErr
	}
	if saveErr := accept(); saveErr != nil {
		return false, fmt.Errorf("saving the new identity for %q: %w", diagnostic.Hostname, saveErr)
	}
	// A broker may still hold a transport authenticated under the old identity.
	_ = sessionbroker.InvalidateAll()
	return true, nil
}

// confirmableIdentityChange returns the explanation and the accept action of a
// refusal the user may confirm: a different identity, or a saved device that
// now answers as unenrolled. accept is nil for every other error.
func confirmableIdentityChange(err error) (*agentdial.PinDiagnostic, func() error) {
	var refusal *agentdial.DeviceIdentityRefusalError
	if errors.As(err, &refusal) && refusal.Accept != nil && refusal.Diagnostic != nil {
		return refusal.Diagnostic, refusal.Accept
	}
	var failure *agentdial.NoAuthenticatedEndpointError
	if errors.As(err, &failure) && failure.Accept != nil && failure.Diagnostic != nil {
		return failure.Diagnostic, failure.Accept
	}
	return nil, nil
}
