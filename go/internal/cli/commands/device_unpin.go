package commands

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
)

// The two stores an unpin can clear, as they are named in its report. They are
// keyed differently on purpose — one by the name the user dials, one by the
// certificate's own identity URN — so a report that did not say which store an
// entry came from would not tell the user what they had just given up.
const (
	clearedConfigPin   = "device pin"
	clearedIdentityPin = "certificate key pin"
)

// clearedPin is one pin an unpin removed.
//
// It exists so the command can print what it did. Clearing is not a single
// keyed delete: one unpin can reach several config keys and several SPKI
// entries, and the version of this code that did that silently is what let an
// over-broad clear (a hostile discovery-cache alias dragging another device's
// pins along) go unnoticed. Anything removed gets named.
type clearedPin struct {
	// store is which of the two pin stores the entry came from.
	store string
	// key is the key the entry was filed under: a hostname for a config pin,
	// an identity URN for an SPKI pin.
	key string
	// identity is the URN the entry names, or "" for a legacy config pin with
	// no asset id — which names an organisation, not a device.
	identity string
}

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
			// Derived outside the config lock: it may read the VM store.
			pinKey := unpinPinKey(target)

			var cleared []clearedPin
			if err := config.Update(func(cfg *config.Config) (bool, error) {
				// Detect the identity form by parsing it, not by guessing at its
				// shape: a hostname is never a spiffe:// URI nor six colon-separated
				// fields beginning "urn:wendy:org", and certs owns what a well-formed
				// identity is.
				if identity, urnErr := certs.ParseIdentityURN(target); urnErr == nil {
					cleared = clearPinsForIdentity(cfg, identity)
				} else if alias, matched, err := parsePrivateDeviceAlias(target); matched {
					if err != nil {
						return false, err
					}
					_, tenant, err := alias.authScope(cfg)
					if err != nil {
						// Without an organization, an explicitly named legacy
						// hostname can still be cleared from the config store.
						if _, found := cfg.DevicePinFor(alias.host); alias.tenant.IsValid() || !found {
							return false, err
						}
					}
					cleared = clearPrivateAliasPins(cfg, alias, tenant)
				} else {
					// The pin key, not the raw argument: a pin recorded via
					// `--device host.local:50051` files under "host.local" (the port
					// stripped), and a user unpinning must be able to hand back exactly
					// what they used to connect.
					cleared = clearPinsGoverning(cfg, pinKey)
				}
				return true, nil
			}); err != nil {
				return fmt.Errorf("unpinning %q: %w", target, err)
			}

			// A prepared session broker may retain an authenticated transport
			// to exactly the device whose trust was just revoked. Unpublish
			// them all: brokers are a per-connect optimization and rebuild on
			// the next dial, so collateral invalidation of other devices'
			// brokers costs one handshake each, while a stale one surviving an
			// unpin would outlive the user's trust decision.
			_ = sessionbroker.InvalidateAll()

			printClearedPins(cmd.OutOrStdout(), cleared)
			fmt.Fprintf(cmd.OutOrStdout(), "Unpinned %q. Use trusted Cloud inventory or enrollment to save its expected identity again.\n", target)
			return nil
		},
	}
}

// clearPrivateAliasPins clears the selected organization's binding and the
// exact legacy host key if it has no known owner or belongs to that organization.
// Without a selected organization, only the exact legacy config key is cleared.
func clearPrivateAliasPins(cfg *config.Config, alias privateDeviceAlias, tenant meshid.Tenant) []clearedPin {
	var cleared []clearedPin
	var identityKeys []string
	keys := []string{alias.host}
	if tenant.IsValid() {
		keys = []string{alias.pinKey(tenant), alias.host}
	}
	for _, key := range keys {
		pin, ok := cfg.DevicePinFor(key)
		if !ok {
			continue
		}
		identity := expectedIdentityForPin(pin)
		inTenant := tenant.IsValid() && identity != nil && identity.TenantUUID == tenant.String()
		hasOwner := identity != nil && identity.TenantUUID != ""
		if key == alias.host && tenant.IsValid() && !inTenant && (alias.tenant.IsValid() || hasOwner) {
			continue
		}
		cfg.ClearDevicePin(key)
		identityKey := configPinIdentityKey(pin)
		cleared = append(cleared, clearedPin{store: clearedConfigPin, key: key, identity: identityKey})
		if inTenant && identity.EntityType == certs.EntityAsset {
			identityKeys = append(identityKeys, identityKey)
		}
	}
	return append(cleared, removeSPKIPins(identityKeys)...)
}

// unpinPinKey is the pin key `wendy device unpin <target>` clears: the key a
// dial of target is checked under. A host:port target is re-aimed first, as a
// dial of it is (vmForwardDialAddr), so a running VM's mTLS forward,
// 127.0.0.1:AgentPort+1, names that VM, not the bare 127.0.0.1 pin every other
// loopback port shares. A bare host is never re-aimed and never names a VM:
// `wendy device unpin 127.0.0.1` clears the shared pin.
func unpinPinKey(target string) string {
	if _, _, err := net.SplitHostPort(target); err == nil {
		return pinKeyForAddr(vmForwardDialAddr(target))
	}
	return pinKeyForAddr(target)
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
		identity := c.identity
		if identity == "" {
			identity = "no recorded identity"
		}
		fmt.Fprintf(w, "Cleared %s %q (%s)\n", c.store, c.key, identity)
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
		cleared, spkiErr = clearPinsForIdentityKeys(cfg, identityKeys)
		return clearedAnyConfigPin(cleared), nil
	})
	// A broker may still hold an authenticated session to the identity just
	// erased; see the unpin command.
	_ = sessionbroker.InvalidateAll()
	printClearedPins(os.Stderr, cleared)
	return errors.Join(err, spkiErr)
}

// clearPinsForIdentity clears everything filed under one certificate identity:
// the SPKI entry keyed by that URN, plus any config pin that derives the same
// URN. Both halves matter — clearing only the SPKI entry would leave the config
// pin behind to refuse the next dial under a different message, which is the
// same dead end from the other direction, and the two stores drifting apart is
// what makes an escape hatch feel unreliable.
//
// Unlike the hostname path there is no aliasing to reason about: the URN IS the
// identity, so "every pin naming this identity" is exactly the right blast
// radius and no discovery-derived data is consulted at all.
func clearPinsForIdentity(cfg *config.Config, identity certs.WendyIdentity) []clearedPin {
	// Best-effort on the SPKI half, as removeSPKIPins explains.
	cleared, _ := clearPinsForIdentityKeys(cfg, []string{identity.IdentityKey()})
	return cleared
}

// clearPinsForIdentityKeys is clearPinsForIdentity for every key in
// identityKeys. It returns what it removed and, unlike removeSPKIPins, why the
// SPKI store could not be updated.
func clearPinsForIdentityKeys(cfg *config.Config, identityKeys []string) ([]clearedPin, error) {
	var cleared []clearedPin
	for _, key := range identityKeys {
		for _, host := range configPinKeysForIdentity(cfg, key) {
			cfg.ClearDevicePin(host)
			cleared = append(cleared, clearedPin{store: clearedConfigPin, key: host, identity: key})
		}
	}
	spki, err := removeSPKIPinsReporting(identityKeys)
	return append(cleared, spki...), err
}

// configPinKeysForIdentity lists the config pin keys whose pin names
// identityKey, sorted so the command's report is deterministic.
func configPinKeysForIdentity(cfg *config.Config, identityKey string) []string {
	if cfg == nil || identityKey == "" {
		return nil
	}
	var keys []string
	for host, pin := range cfg.DevicePins {
		if configPinIdentityKey(pin) == identityKey {
			keys = append(keys, host)
		}
	}
	sort.Strings(keys)
	return keys
}

// clearPinsGoverning drops the pins that govern a dial to pinKey — the
// governing config pin, the config pins under this device's other names, and
// the SPKI entries those pins identify — and returns what it removed. It
// mutates cfg; saving is the caller's job.
//
// It clears more than the single key lookupPin would return because "unpin" has
// to terminate. A device pinned under both its mDNS hostname and the cloud
// roster's asset name would otherwise refuse under one pin, be unpinned, and
// refuse again under the other — a user watching that happen learns the command
// does not work.
//
// The bound on that: an alias key is cleared only when its pin names the SAME
// (org, asset) as the governing pin. The alias list comes from the discovery
// cache, which is filled verbatim from unauthenticated mDNS TXT records, so an
// attacker who spoofs the hostname a user is about to unpin can put any
// displayname or mesh name they like in it — including another device's. Under
// the previous rule (clear every candidate) that made `wendy device unpin
// thor.local` delete the victim's pin and SPKI entry too, turning the escape
// hatch into a downgrade primitive: the victim's next connect became a
// permissive first use. Requiring the alias's pin to name the same device is
// what makes a hostile alias inert — it names a pin for a different asset, so
// it is not this device's pin, so it is left alone.
//
// A pin with no asset id is never matched as an alias. It names an
// organisation, not a device, so "same identity" cannot be established for it,
// and two unrelated legacy pins in one org must not be treated as one device.
// The governing key itself is always cleared, so this only ever costs a second
// unpin in the pathological case, never the escape hatch.
//
// SPKI entries are derived from the pins actually cleared, plus the discovery
// cache's identity when there is no config pin at all. The second source is
// what covers the store that gets written where no config pin ever does —
// getAgentVersionAtAddress runs the ladder with the SPKI store for every device
// the mDNS prober enumerates, so `wendy device list` alone leaves SPKI entries
// with no config pin behind them. When a config pin does exist, the cache is
// believed only where it agrees with that pin: a disagreeing cache is either
// stale or hostile, and in neither case does it name this device.
func clearPinsGoverning(cfg *config.Config, pinKey string) []clearedPin {
	if cfg == nil || pinKey == "" {
		return nil
	}

	// The governing pin is what a dial to pinKey would actually be judged
	// against, so it is also what defines "this device" for everything below.
	// Resolving it through the same lookupPin the dial path uses is what keeps
	// the refusal and its escape hatch talking about the same pin.
	governing, governingKey, pinned := lookupPin(cfg, pinKey)

	var cleared []clearedPin
	var identityKeys []string
	for _, key := range pinCandidateKeys(pinKey) {
		pin, ok := cfg.DevicePinFor(key)
		if !ok {
			continue
		}
		isGoverning := normalizeMDNSHost(key) == normalizeMDNSHost(governingKey)
		if !isGoverning && !sameConfigPinIdentity(pin, governing) {
			continue
		}
		cfg.ClearDevicePin(key)
		// Read the pin BEFORE it is gone: it is the only place the (org, asset)
		// pair needed to compute the SPKI store's key lives. A legacy pin (no
		// AssetID) has no derivable key — not a failure, just nothing to remove.
		identity := configPinIdentityKey(pin)
		cleared = append(cleared, clearedPin{store: clearedConfigPin, key: key, identity: identity})
		if identity != "" {
			identityKeys = append(identityKeys, identity)
		}
	}

	if key := cachedIdentityKey(pinKey); key != "" && (!pinned || key == configPinIdentityKey(governing)) {
		identityKeys = append(identityKeys, key)
	}

	// A Closed device's key is pinned under the name itself: its
	// certificate carries no identity to file it under.
	identityKeys = append(identityKeys, devicepin.LocalPinKey(pinKey))

	return append(cleared, removeSPKIPins(identityKeys)...)
}

// configPinIdentityKey is the SPKI store key a config pin names, or "" for a
// legacy pin written before asset ids were recorded — which names an
// organisation and a cloud, not a device, and so identifies no SPKI entry.
//
// A recorded principal wins: the SPKI store files a pki-core-issued device
// under its tenant SPIFFE principal, and the (org, asset) pair cannot be turned
// back into one without the tenant. That is the whole reason DevicePin carries
// it.
func configPinIdentityKey(pin config.DevicePin) string {
	if pin.Principal != "" {
		return pin.Principal
	}
	if pin.AssetID == "" {
		return ""
	}
	return certs.WendyIdentity{
		OrgID:      int32(pin.OrgID),
		EntityType: certs.EntityAsset,
		EntityID:   pin.AssetID,
	}.IdentityKey()
}

// sameConfigPinIdentity reports whether two config pins name the same device —
// same organisation and same asset. Pins with no asset id never match, not even
// each other: they constrain an org, and treating two of them as one device is
// how an unpin reaches a pin the user never named.
func sameConfigPinIdentity(a, b config.DevicePin) bool {
	key := configPinIdentityKey(a)
	return key != "" && key == configPinIdentityKey(b)
}

// cachedIdentityKey derives the SPKI store's key for pinKey from the discovery
// cache, which records the asset and org a device advertised. It is the only
// lookup that reaches an SPKI entry belonging to a host with no asset-bearing
// config pin — the `wendy device list` case above, where nothing else in local
// state ties the hostname the user types to the asset URN the store is keyed
// by.
//
// What it returns is NOT trustworthy: Cache.Replace writes mDNS TXT records
// verbatim, so an attacker on the LAN chooses this value for any hostname they
// can answer for. It is safe only because of how the caller uses it — as a
// candidate that must agree with the governing config pin before anything is
// deleted, and as a sole source only when there is no config pin to disagree
// with. An earlier version of this comment claimed the worst case was "removing
// a pin the user was already asking to remove"; that was wrong, because it
// assumed the advertised asset belonged to the device being unpinned, and the
// whole point of spoofing it is that it does not.
//
// Returns "" when the cache is unavailable, has no entry, or the entry carries
// no asset identity.
func cachedIdentityKey(pinKey string) string {
	entry, ok := cachedDeviceHostEntry(pinKey)
	if !ok || entry.AssetID <= 0 || entry.OrgID <= 0 {
		return ""
	}
	return certs.WendyIdentity{
		OrgID:      entry.OrgID,
		EntityType: certs.EntityAsset,
		EntityID:   strconv.Itoa(int(entry.AssetID)),
	}.IdentityKey()
}

// removeSPKIPins drops the given identity keys from the SPKI pin store and
// reports the ones that were actually there. Duplicates are collapsed, so a key
// reached twice (a config pin and the cache agreeing, as they should) is
// reported once.
//
// Best-effort: an unopenable store leaves the config side of the unpin done,
// which is strictly better than failing the command outright.
func removeSPKIPins(identityKeys []string) []clearedPin {
	cleared, _ := removeSPKIPinsReporting(identityKeys)
	return cleared
}

// removeSPKIPinsReporting is removeSPKIPins that also returns why an entry
// could not be removed. It still removes every key it can.
func removeSPKIPinsReporting(identityKeys []string) ([]clearedPin, error) {
	if len(identityKeys) == 0 {
		return nil, nil
	}
	// Same config-directory resolution as openPinStore, but that helper returns
	// certs.PinChecker, which only exposes CheckAndUpdate — not Remove. Open the
	// concrete store directly.
	dir, err := config.ConfigDir()
	if err != nil {
		return nil, fmt.Errorf("opening the certificate key pin store: %w", err)
	}
	store, err := devicepin.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("opening the certificate key pin store: %w", err)
	}
	var cleared []clearedPin
	var errs []error
	seen := map[string]bool{}
	for _, key := range identityKeys {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		// Has before Remove: Remove reports success for a key that was never
		// there, and reporting entries we did not remove would make the command's
		// own account of its blast radius useless.
		if !store.Has(key) {
			continue
		}
		if err := store.Remove(key); err != nil {
			errs = append(errs, fmt.Errorf("removing certificate key pin %q: %w", key, err))
			continue
		}
		cleared = append(cleared, clearedPin{store: clearedIdentityPin, key: key, identity: key})
	}
	return cleared, errors.Join(errs...)
}

// clearedAnyConfigPin reports whether a clear touched the config store, which
// is the only half that needs cfg written back — the SPKI store flushes itself.
func clearedAnyConfigPin(cleared []clearedPin) bool {
	for _, c := range cleared {
		if c.store == clearedConfigPin {
			return true
		}
	}
	return false
}
