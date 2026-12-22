// Package unpin revokes local trust bindings without connecting to a device.
package unpin

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
	"github.com/wendylabsinc/wendy/go/internal/shared/privatealias"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// The two stores an unpin can clear, as they are named in its report. They are
// keyed differently on purpose — one by the name the user dials, one by the
// certificate's own identity URN — so a report that did not say which store an
// entry came from would not tell the user what they had just given up.
const (
	clearedConfigPin   = "device pin"
	clearedIdentityPin = "certificate key pin"
)

// ClearedPin is one pin an unpin removed.
//
// It exists so the command can print what it did. Clearing is not a single
// keyed delete: one unpin can reach several config keys and several SPKI
// entries, and the version of this code that did that silently is what let an
// over-broad clear (a hostile discovery-cache alias dragging another device's
// pins along) go unnoticed. Anything removed gets named.
type ClearedPin struct {
	// Store is which of the two pin stores the entry came from.
	Store string
	// Key is the key the entry was filed under: a hostname for a config pin,
	// an identity URN for an SPKI pin.
	Key string
	// Identity is the URN the entry names, or "" for a legacy config pin with
	// no asset id — which names an organisation, not a device.
	Identity string
}

// Resolver keeps the pin lookup inputs consistent with the caller's dial path.
type Resolver struct {
	PinKeyForAddr     func(string) string
	VMForwardDialAddr func(string) string
	CachedEntry       func(string) (discoverycache.Entry, bool)
	RefuseIdentity    func(string, ...any) error
}

func DefaultResolver() Resolver {
	return Resolver{PinKeyForAddr: pintarget.PinKeyForAddr, VMForwardDialAddr: pintarget.VMForwardDialAddr,
		CachedEntry: pintarget.CachedDeviceHostEntry, RefuseIdentity: fmt.Errorf}
}

// Device revokes a saved target and invalidates live broker sessions.
func Device(target string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("missing saved identity target")
	}
	_, err := DefaultResolver().Clear(target)
	return err
}

// Clear reports each removed entry so command-line clients can display it.
func (r Resolver) Clear(target string) ([]ClearedPin, error) {
	target = strings.TrimSpace(target)
	// Derived outside the config lock: it may read the VM store.
	pinKey := r.pinKey(target)

	var cleared []ClearedPin
	if err := config.Update(func(cfg *config.Config) (bool, error) {
		// Detect the identity form by parsing it, not by guessing at its
		// shape: a hostname is never a spiffe:// URI nor six colon-separated
		// fields beginning "urn:wendy:org", and certs owns what a well-formed
		// identity is.
		if identity, urnErr := certs.ParseIdentityURN(target); urnErr == nil {
			cleared = ClearPinsForIdentity(cfg, identity)
		} else if alias, matched, err := privatealias.Parse(target); matched {
			if err != nil {
				return false, err
			}
			_, tenant, err := alias.AuthScope(cfg, r.RefuseIdentity)
			if err != nil {
				// Without an organization, an explicitly named legacy
				// hostname can still be cleared from the config store.
				if _, found := cfg.DevicePinFor(alias.Host); alias.Tenant.IsValid() || !found {
					return false, err
				}
			}
			cleared = clearPrivateAliasPins(cfg, alias, tenant)
		} else {
			// The pin key, not the raw argument: a pin recorded via
			// `--device host.local:50051` files under "host.local" (the port
			// stripped), and a user unpinning must be able to hand back exactly
			// what they used to connect.
			cleared = r.ClearPinsGoverning(cfg, pinKey)
		}
		return true, nil
	}); err != nil {
		return nil, fmt.Errorf("unpinning %q: %w", target, err)
	}

	// A prepared session broker may retain an authenticated transport
	// to exactly the device whose trust was just revoked. Unpublish
	// them all: brokers are a per-connect optimization and rebuild on
	// the next dial, so collateral invalidation of other devices'
	// brokers costs one handshake each, while a stale one surviving an
	// unpin would outlive the user's trust decision.
	_ = sessionbroker.InvalidateAll()

	return cleared, nil
}

// clearPrivateAliasPins clears the selected organization's binding and the
// exact legacy host key if it has no known owner or belongs to that organization.
// Without a selected organization, only the exact legacy config key is cleared.
func clearPrivateAliasPins(cfg *config.Config, alias privatealias.Alias, tenant meshid.Tenant) []ClearedPin {
	var cleared []ClearedPin
	var identityKeys []string
	keys := []string{alias.Host}
	if tenant.IsValid() {
		keys = []string{alias.PinKey(tenant), alias.Host}
	}
	for _, key := range keys {
		pin, ok := cfg.DevicePinFor(key)
		if !ok {
			continue
		}
		identity := enrollflow.ExpectedIdentityForPin(pin)
		inTenant := tenant.IsValid() && identity != nil && identity.TenantUUID == tenant.String()
		hasOwner := identity != nil && identity.TenantUUID != ""
		if key == alias.Host && tenant.IsValid() && !inTenant && (alias.Tenant.IsValid() || hasOwner) {
			continue
		}
		cfg.ClearDevicePin(key)
		identityKey := configPinIdentityKey(pin)
		cleared = append(cleared, ClearedPin{Store: clearedConfigPin, Key: key, Identity: identityKey})
		if inTenant && identity.EntityType == certs.EntityAsset {
			identityKeys = append(identityKeys, identityKey)
		}
	}
	return append(cleared, removeSPKIPins(identityKeys)...)
}

// pinKey is the pin key `wendy device unpin <target>` clears: the key a
// dial of target is checked under. A host:port target is re-aimed first, as a
// dial of it is (r.VMForwardDialAddr), so a running VM's mTLS forward,
// 127.0.0.1:AgentPort+1, names that VM, not the bare 127.0.0.1 pin every other
// loopback port shares. A bare host is never re-aimed and never names a VM:
// `wendy device unpin 127.0.0.1` clears the shared pin.
func (r Resolver) pinKey(target string) string {
	if _, _, err := net.SplitHostPort(target); err == nil {
		return r.PinKeyForAddr(r.VMForwardDialAddr(target))
	}
	return r.PinKeyForAddr(target)
}

// ClearPinsForIdentity clears everything filed under one certificate identity:
// the SPKI entry keyed by that URN, plus any config pin that derives the same
// URN. Both halves matter — clearing only the SPKI entry would leave the config
// pin behind to refuse the next dial under a different message, which is the
// same dead end from the other direction, and the two stores drifting apart is
// what makes an escape hatch feel unreliable.
//
// Unlike the hostname path there is no aliasing to reason about: the URN IS the
// identity, so "every pin naming this identity" is exactly the right blast
// radius and no discovery-derived data is consulted at all.
func ClearPinsForIdentity(cfg *config.Config, identity certs.WendyIdentity) []ClearedPin {
	// Best-effort on the SPKI half, as removeSPKIPins explains.
	cleared, _ := ClearPinsForIdentityKeys(cfg, []string{identity.IdentityKey()})
	return cleared
}

// ClearPinsForIdentityKeys is ClearPinsForIdentity for every key in
// identityKeys. It returns what it removed and, unlike removeSPKIPins, why the
// SPKI store could not be updated.
func ClearPinsForIdentityKeys(cfg *config.Config, identityKeys []string) ([]ClearedPin, error) {
	var cleared []ClearedPin
	for _, key := range identityKeys {
		for _, host := range configPinKeysForIdentity(cfg, key) {
			cfg.ClearDevicePin(host)
			cleared = append(cleared, ClearedPin{Store: clearedConfigPin, Key: host, Identity: key})
		}
	}
	spki, err := RemoveSPKIPinsReporting(identityKeys)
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

// ClearPinsGoverning drops the pins that govern a dial to pinKey — the
// governing config pin, the config pins under this device's other names, and
// the SPKI entries those pins identify — and returns what it removed. It
// mutates cfg; saving is the caller's job.
//
// It clears more than the single key pintarget.LookupPin would return because "unpin" has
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
func (r Resolver) ClearPinsGoverning(cfg *config.Config, pinKey string) []ClearedPin {
	if cfg == nil || pinKey == "" {
		return nil
	}

	// The governing pin is what a dial to pinKey would actually be judged
	// against, so it is also what defines "this device" for everything below.
	// Resolving it through the same pintarget.LookupPin the dial path uses is what keeps
	// the refusal and its escape hatch talking about the same pin.
	governing, governingKey, pinned := pintarget.LookupPin(cfg, pinKey)

	var cleared []ClearedPin
	var identityKeys []string
	for _, key := range pintarget.Candidates(pinKey, r.CachedEntry) {
		pin, ok := cfg.DevicePinFor(key)
		if !ok {
			continue
		}
		isGoverning := pintarget.NormalizeMDNSHost(key) == pintarget.NormalizeMDNSHost(governingKey)
		if !isGoverning && !sameConfigPinIdentity(pin, governing) {
			continue
		}
		cfg.ClearDevicePin(key)
		// Read the pin BEFORE it is gone: it is the only place the (org, asset)
		// pair needed to compute the SPKI store's key lives. A legacy pin (no
		// AssetID) has no derivable key — not a failure, just nothing to remove.
		identity := configPinIdentityKey(pin)
		cleared = append(cleared, ClearedPin{Store: clearedConfigPin, Key: key, Identity: identity})
		if identity != "" {
			identityKeys = append(identityKeys, identity)
		}
	}

	if key := r.cachedIdentityKey(pinKey); key != "" && (!pinned || key == configPinIdentityKey(governing)) {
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
func (r Resolver) cachedIdentityKey(pinKey string) string {
	entry, ok := r.CachedEntry(pinKey)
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
func removeSPKIPins(identityKeys []string) []ClearedPin {
	cleared, _ := RemoveSPKIPinsReporting(identityKeys)
	return cleared
}

// RemoveSPKIPinsReporting is removeSPKIPins that also returns why an entry
// could not be removed. It still removes every key it can.
func RemoveSPKIPinsReporting(identityKeys []string) ([]ClearedPin, error) {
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
	var cleared []ClearedPin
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
		cleared = append(cleared, ClearedPin{Store: clearedIdentityPin, Key: key, Identity: key})
	}
	return cleared, errors.Join(errs...)
}

// ClearedAnyConfigPin reports whether a clear touched the config store, which
// is the only half that needs cfg written back — the SPKI store flushes itself.
func ClearedAnyConfigPin(cleared []ClearedPin) bool {
	for _, c := range cleared {
		if c.Store == clearedConfigPin {
			return true
		}
	}
	return false
}
