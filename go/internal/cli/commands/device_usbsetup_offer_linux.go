//go:build linux

package commands

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/usbsetup"
)

var usbGadgetIfaceNames = discovery.USBNetworkInterfaceNames

// maybeOfferUSBSetup detects an unconfigured Wendy USB gadget link and, with
// the user's consent, configures it by re-executing the hidden "__usb-setup"
// subcommand under sudo. Without a terminal to ask on (or with --json) it only
// prints a notice saying how to set the link up. It is best-effort: any
// failure is reported but never aborts discovery.
func maybeOfferUSBSetup(ctx context.Context) error {
	iface := pendingUSBSetupIface()
	if iface == "" {
		return nil
	}
	if jsonOutput || !isInteractiveTerminal() {
		// Nobody can answer the prompt (an agent, a script): say why the device
		// is missing rather than leave it silently absent. cliNotice writes to
		// stderr, so JSON on stdout stays intact.
		cliNotice("%s", usbsetup.Notice(iface))
		return nil
	}

	fmt.Printf("Found a Wendy USB device whose host link isn't configured (%s).\n", iface)
	confirmed, err := tui.Confirm("Configure the USB link to this Wendy device now?")
	if err != nil {
		if !errors.Is(err, tui.ErrCancelled) {
			fmt.Printf("Skipping USB setup: %v\n", err)
		}
		return nil
	}
	if !confirmed {
		fmt.Println("Skipping. Connect by IP with --device, or re-run 'wendy discover' later.")
		return nil
	}

	// tui.Confirm has fully exited here, so the terminal is back in cooked mode
	// and sudo can prompt for a password safely.
	if err := preAuthElevation(); err != nil {
		fmt.Printf("USB setup needs sudo: %v\n", err)
		return nil
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Printf("USB setup failed: %v\n", err)
		return nil
	}
	cmd := exec.CommandContext(ctx, "sudo", self, "__usb-setup", "--iface", iface)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Println("USB setup didn't complete; see the message above.")
	}
	return nil
}
