package commands

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/unpin"
)

type clearedPin = unpin.ClearedPin

func unpinResolver() unpin.Resolver {
	return unpin.Resolver{PinKeyForAddr: cliDial.PinKeyForAddr, VMForwardDialAddr: cliDial.VMForwardDialAddr,
		CachedEntry: cliDial.CachedDeviceHostEntry, RefuseIdentity: privateAliasRefusal}
}

func clearPinsGoverning(cfg *config.Config, key string) []clearedPin {
	return unpinResolver().ClearPinsGoverning(cfg, key)
}

func clearPinsForIdentity(cfg *config.Config, identity certs.WendyIdentity) []clearedPin {
	return unpin.ClearPinsForIdentity(cfg, identity)
}

func removeSPKIPinsReporting(keys []string) ([]clearedPin, error) {
	return unpin.RemoveSPKIPinsReporting(keys)
}

func clearedAnyConfigPin(cleared []clearedPin) bool { return unpin.ClearedAnyConfigPin(cleared) }

// newDeviceUnpinCmd is the escape hatch every identity refusal in
// enforceDeviceIdentity, challengeUnprovisionedDevice, and spkiRefusal points
// at by name. Until this command exists, hitting one of those refusals is a
// dead end: the CLI tells the user to run it, and there is nothing to run.
//
// It takes either name a refusal can print, because the two refusals do not
// print the same kind of name. A config-pin refusal names a hostname; an SPKI
// refusal can only name the certificate identity URN the SPKI store is keyed
// by, and for the dials that reach that store there is often no hostname to
// offer — `wendy device list` and the picker dial the IP first, and nothing in
// local state ties an IP to an asset URN. Accepting the URN is what makes those
// refusals recoverable without hand-editing known_devices.json.
//
// Unpinning clears local trust state only. It never dials the device — the
// whole point is to work when the device is offline, wiped, or gone, which is
// exactly when a pin most needs clearing.
func newDeviceUnpinCmd() *cobra.Command {
	return &cobra.Command{
		Hidden: true,
		Use:    "unpin <hostname|identity>",
		Short:  "Clear the recorded identity pin for a device",
		Long: "Clear the recorded identity pin for a device. Refresh the binding from trusted\n" +
			"Cloud inventory or enrollment before connecting to an enrolled device again.\n" +
			"Accepts either the hostname you connect to or the identity a refusal\n" +
			"prints (spiffe://wendy.sh/tenant/<uuid>/device/<id>, or the legacy\n" +
			"urn:wendy:org:<org>:asset:<id>).\n" +
			"Use this after an intentional unenrollment, reflash, factory reset,\n" +
			"or move to another organization —\n" +
			"anything that made 'wendy device unpin' the CLI's own suggestion.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := strings.TrimSpace(args[0])
			cleared, err := unpinResolver().Clear(target)
			if err != nil {
				return err
			}
			printClearedPins(cmd.OutOrStdout(), cleared)
			fmt.Fprintf(cmd.OutOrStdout(), "Unpinned %q. Use trusted Cloud inventory or enrollment to save its expected identity again.\n", target)
			return nil
		},
	}
}

// printClearedPins reports every entry an unpin removed, one line each.
//
// Unpinning one name can legitimately clear several entries, and the user is
// the only one who can tell "that is the device I meant" from "that is not my
// device". Printing nothing when nothing matched is also the answer to
// "unpinning something already unpinned" — the command still exits 0, it just
// has nothing to report.
func printClearedPins(w io.Writer, cleared []clearedPin) {
	for _, c := range cleared {
		identity := c.Identity
		if identity == "" {
			identity = "no recorded identity"
		}
		fmt.Fprintf(w, "Cleared %s %q (%s)\n", c.Store, c.Key, identity)
	}
}

// forgetResetDeviceIdentity is `wendy device unpin <identity>` run on the
// user's behalf by `wendy device unenroll`, once the device has confirmed that
// it erased identity. From then on every pin naming it describes a certificate
// the device can never present again, so keeping them only refuses each later
// connection to the now-unprovisioned device (WDY-3974).
//
// Call it only after the device's own reset. A Cloud-only unenrollment leaves
// the device holding and presenting its certificate, and its pin is still the
// binding the next connection must be judged against.
//
// It clears by identity, as unpin does when handed a URN: the identity is
// exact, so no discovery-derived alias is consulted, and pins the device
// collected under other names go with it rather than refusing the next dial
// under those names. One identity can be filed under more than one key — a
// numeric enrollment's urn:wendy URN and the tenant SPIFFE principal its
// certificate also carries — so the caller passes every key it knows. What it
// cleared goes to stderr, as clearDevicePinForRepin's does — stdout may be
// carrying the command's JSON.
//
// Unlike unpin it reports an SPKI store it could not update: unenroll reports
// any error with its result (the legacy path adds the unpin commands that
// finish the clear), and a half-done clear that said nothing would read as a
// clean reset.
func forgetResetDeviceIdentity(identityKeys ...string) error {
	var cleared []clearedPin
	var spkiErr error
	err := config.Update(func(cfg *config.Config) (bool, error) {
		cleared, spkiErr = unpin.ClearPinsForIdentityKeys(cfg, identityKeys)
		return clearedAnyConfigPin(cleared), nil
	})
	// A broker may still hold an authenticated session to the identity just
	// erased; see the unpin command.
	_ = sessionbroker.InvalidateAll()
	printClearedPins(os.Stderr, cleared)
	return errors.Join(err, spkiErr)
}
