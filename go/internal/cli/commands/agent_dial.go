package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
)

var cliDial = func() *agentdial.Dialer {
	d := agentdial.New()
	d.WarnLocalKey = func(ctx context.Context, err error) {
		if !isNativeDial(ctx) && !jsonOutput {
			fmt.Fprintf(os.Stderr, "Warning: this computer's local key was not used: %v\n", err)
		}
	}
	return d
}()

var pinStyle = &agentdial.PinStyle{ErrorMessage: tui.ErrorMessage, Dim: tui.Dim, Command: tui.Command}

// RenderPinFailure styles the pin diagnostic while preserving context from callers.
func RenderPinFailure(err error) (string, bool) {
	var diagnostic interface {
		error
		PinMessage(*agentdial.PinStyle) string
	}
	if errors.As(err, &diagnostic) && strings.Contains(err.Error(), diagnostic.Error()) {
		return strings.Replace(err.Error(), diagnostic.Error(), diagnostic.PinMessage(pinStyle), 1), true
	}
	return "", false
}
