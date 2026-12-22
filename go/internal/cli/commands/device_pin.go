package commands

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

func displayCloud(c string) string {
	if c == "" {
		return "an unknown cloud"
	}
	return c
}

// observeDeviceIdentityFn is a seam over observeDeviceIdentity: only a real
// TLS handshake can set the verified server identity it reads, so a test of
// the paths that enforce a pin stubs the reading instead.
var observeDeviceIdentityFn = observeDeviceIdentity

// observeDeviceIdentity reads what conn proved about the device it reached.
func observeDeviceIdentity(conn *grpcclient.AgentConnection) agentdial.ObservedIdentity {
	if conn == nil || !conn.IsMTLS || conn.CertInfo == nil {
		return agentdial.ObservedIdentity{}
	}
	obs := agentdial.ObservedIdentity{MTLS: true, OrgID: conn.CertInfo.OrganizationID}
	id, verified := conn.ObservedServerIdentity()
	if tenant := conn.CertInfo.TenantUUID(); tenant != "" {
		parsed, err := certs.ParsePrincipal(id.Principal)
		if !verified || err != nil || parsed.TenantUUID != tenant || id.TenantUUID != tenant ||
			parsed.EntityType != certs.EntityAsset || parsed.EntityType != id.EntityType || parsed.EntityID != id.EntityID {
			obs.IdentityErr = fmt.Errorf("verified device identity does not match authenticated tenant %s", tenant)
			return obs
		}
	}
	// Only an "asset" entity is a device; a "user" URN on a server cert would
	// be a misissued certificate, and pinning it would be meaningless.
	if verified && id.EntityType == certs.EntityAsset {
		obs.AssetID = id.EntityID
		obs.Principal = id.Principal
	}
	return obs
}

// enforceDevicePin checks the (organisation, cloud host, asset) pin for a
// freshly connected device (WDY-1149) and records or challenges it.
func enforceDevicePin(hostname string, conn *grpcclient.AgentConnection) error {
	return enforceDevicePinAt(hostname, "", conn)
}

// enforceDevicePinAt is enforceDevicePin for a connection a front door dialled
// at dialAddr, the address the user typed ("" for one some fallback
// substituted for the dial). The address matters only for a connection judged
// under a running VM's vm:<name> key at its literal 127.0.0.1 forward: its
// accepted identity is then also recorded under the bare 127.0.0.1 key, as
// main recorded the same typed connection (see typedVMBarePinKey and
// recordTypedVMBarePin). Every other connection ignores it.
func enforceDevicePinAt(hostname, dialAddr string, conn *grpcclient.AgentConnection) error {
	if conn == nil {
		return nil
	}
	// No key, no pin: the caller reached something whose address is not an
	// identity, such as a VM behind a loopback forward.
	if hostname != "" {
		if err := enforceDeviceIdentityAt(hostname, agentdial.TypedVMBarePinKey(hostname, dialAddr), observeDeviceIdentityFn(conn)); err != nil {
			return err
		}
	}
	noteNoSavedIdentity(hostname, conn)
	return nil
}

var (
	noSavedIdentityNoticeMu sync.Mutex
	noSavedIdentityNoticed  = map[string]bool{}
)

// noteNoSavedIdentity tells the user, once per device per command, that a
// connection was made without a saved identity to check the device against.
// It is a notice, never an error: the device decides whether it accepts us.
func noteNoSavedIdentity(name string, conn *grpcclient.AgentConnection) {
	if conn == nil || !conn.NoSavedIdentity {
		return
	}
	if name == "" {
		name = conn.Host
	}
	noteNoSavedIdentityName(name, conn.IsMTLS)
}

func noteNoSavedIdentityName(name string, mTLS bool) {
	noSavedIdentityNoticeMu.Lock()
	seen := noSavedIdentityNoticed[name]
	noSavedIdentityNoticed[name] = true
	noSavedIdentityNoticeMu.Unlock()
	if seen {
		return
	}
	if jsonOutput {
		plainNotice("%s", noSavedIdentityNotice(name, mTLS))
		return
	}
	cliNotice("%s", noSavedIdentityNotice(tui.Device(name), mTLS))
}

func noSavedIdentityNotice(name string, mTLS bool) string {
	if mTLS {
		return fmt.Sprintf("First contact with %s: its identity was not verified against a saved device binding.", name)
	}
	return fmt.Sprintf("The connection to %s is unencrypted and Wendy could not verify the identity of the device.", name)
}

// enforceDeviceIdentity compares what a connection proved about a device
// against the pin recorded for its hostname:
//
//   - first use   → record the pin, proceed
//   - match       → proceed; a renewed or re-enrolled cert for the same
//     organisation + cloud + asset is expected and never challenged
//   - legacy pin  → backfill the observed asset id, proceed
//   - mismatch    → explain what changed and refuse
//   - unprovisioned, but pinned → same refusal: a device we have seen enrolled
//     answering with no identity at all has been reflashed, factory reset, or
//     replaced by something squatting its name
//
// A mismatch is answered like an SSH host-key change: an interactive user is
// shown both identities and asked, default no (see acceptChangedIdentity).
// Without a terminal it is refused. The unprovisioned refusal is unconditional;
// `wendy device unpin <host>` is the deliberate act that resolves it.
//
// A device with no pin that answers unprovisioned is the ordinary
// out-of-the-box case and passes silently. It is best-effort about local state:
// a config read/write/lock failure never blocks an already-verified connection
// — and never skips the check either (see the read-only fallback below).
func enforceDeviceIdentity(hostname string, obs agentdial.ObservedIdentity) error {
	return enforceDeviceIdentityAt(hostname, "", obs)
}

// enforceDeviceIdentityAt is enforceDeviceIdentity for a typed connection to a
// running VM: an accepted identity is also recorded under bareKey (see
// recordTypedVMBarePin), in the same locked update. An empty bareKey records
// nothing extra.
func enforceDeviceIdentityAt(hostname, bareKey string, obs agentdial.ObservedIdentity) error {
	var refusal error
	judged := false
	// Under the config lock so a pin recorded here cannot be reverted by, or
	// revert, another wendy process's concurrent write.
	updateErr := config.Update(func(cfg *config.Config) (bool, error) {
		judged = true
		changed, err := applyDeviceIdentity(cfg, hostname, bareKey, obs)
		refusal = err
		return changed && err == nil, nil
	})
	if judged {
		return refusal
	}
	// Update never reached the check: the lock could not be taken (a read-only
	// config dir, a hung wendy process) or the config could not be read.
	// Recording a pin needs the lock; judging one must not, or an unwritable
	// ~/.wendy would switch enforcement off. Judge what can be read.
	cfg, err := config.Load()
	if err != nil {
		return nil
	}
	before := maps.Clone(cfg.DevicePins)
	changed, refusal := applyDeviceIdentity(cfg, hostname, bareKey, obs)
	switch decideFallbackAction(updateErr, changed, refusal) {
	case fallbackWarnUnrecorded:
		// Another wendy process holds config.lock — hung, or just busy. Writing
		// without the lock risks reverting that process's own change, so this
		// verdict is judged but never recorded here. Say so, naming every key
		// it would have written: without a warning, the next connection there
		// would silently treat this as a first use (or a swap) all over again.
		fmt.Fprint(os.Stderr, unrecordedIdentityWarning(hostname, unrecordedPinKeys(before, cfg.DevicePins), updateErr))
	case fallbackSaveUnlocked:
		// The lock file itself could not be opened or created (a read-only or
		// foreign-owned config dir), or Update's own Load failed after taking
		// the lock. No process can be holding a lock that could not even be
		// opened, so this is exactly main's pre-lock behaviour: an unlocked
		// best-effort save that can lose to a concurrent writer but never
		// accepts anything. Skipping it here would silently reopen the
		// trust-on-first-use window main did not have.
		_ = config.Save(cfg)
	}
	return refusal
}

// unrecordedPinKeys lists, sorted, the pin keys a verdict changed in after
// that are not so in before: what the lock fallback judged but could not
// record.
func unrecordedPinKeys(before, after map[string]config.DevicePin) []string {
	var keys []string
	for key, pin := range after {
		if prev, ok := before[key]; !ok || prev != pin {
			keys = append(keys, key)
		}
	}
	for key := range before {
		if _, ok := after[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// unrecordedIdentityWarning is the lock fallback's warning that a verdict was
// judged but not recorded. It names every key that verdict would have written
// — for a typed connection to a running VM that can be the bare 127.0.0.1
// alone, or beside vm:<name> — and hostname only when it has no list.
func unrecordedIdentityWarning(hostname string, keys []string, updateErr error) string {
	if len(keys) == 0 {
		keys = []string{hostname}
	}
	quoted := make([]string, len(keys))
	for i, key := range keys {
		quoted[i] = strconv.Quote(key)
	}
	return fmt.Sprintf("wendy: device identity for %s was not recorded: another wendy process holds the config lock (%v)\n", strings.Join(quoted, " and "), updateErr)
}

// fallbackAction is what enforceDeviceIdentity's read-only fallback does with
// a verdict config.Update could not reach.
type fallbackAction int

const (
	// fallbackNothing covers a refusal (already returned as-is; nothing to
	// save) and a verdict with nothing to record at all.
	fallbackNothing fallbackAction = iota
	// fallbackWarnUnrecorded is a verdict that would have written a pin, lost
	// because another wendy process holds config.lock.
	fallbackWarnUnrecorded
	// fallbackSaveUnlocked is a verdict that would have written a pin, tried
	// unlocked because the lock itself could not be taken by anyone.
	fallbackSaveUnlocked
)

// decideFallbackAction chooses what enforceDeviceIdentity's read-only fallback
// does with applyDeviceIdentity's verdict, given the error config.Update
// returned before it could reach that verdict. It is pure so the branch that
// distinguishes "another process holds the lock" from "the lock could not be
// taken at all" is testable without a real 10s lock-contention wait: the
// timeout shape itself is covered by config's own
// TestUpdateGivesUpWhileAnotherProcessHoldsTheLock.
//
// changed && refusal == nil is the only case with anything to lose — a
// refusal is returned exactly as it would have been under the lock, and
// "nothing to save" needs nothing done either way.
func decideFallbackAction(updateErr error, changed bool, refusal error) fallbackAction {
	if !changed || refusal != nil {
		return fallbackNothing
	}
	if errors.Is(updateErr, flock.ErrTimeout) {
		return fallbackWarnUnrecorded
	}
	return fallbackSaveUnlocked
}

// applyDeviceIdentity is enforceDeviceIdentity's decision, made against cfg and
// recorded into it. changed reports whether cfg must be saved; refusal is the
// error to return when the device must not be used (cfg is then unchanged).
//
// The decision is made under hostname alone. An accepted mTLS judgement then
// also records the identity under bareKey, when there is one — which can only
// add a pin or adopt an asset, never refuse (see recordTypedVMBarePin).
func applyDeviceIdentity(cfg *config.Config, hostname, bareKey string, obs agentdial.ObservedIdentity) (changed bool, refusal error) {
	if obs.IdentityErr != nil {
		return false, obs.IdentityErr
	}
	if !obs.MTLS {
		return false, challengeUnprovisionedDevice(cfg, hostname)
	}

	cloud := agentdial.CloudGRPCForIdentity(cfg, obs)
	switch evaluateObservedDevicePin(cfg, hostname, obs, cloud) {
	case config.PinMatch:
		// Backfill the principal into a pin that matches but predates the SPIFFE
		// cutover. Same silent upgrade as PinAdoptAsset: nothing about the trust
		// decision changes, the pin just gains the key an unpin needs to find
		// the device's SPKI entry.
		if prev, ok := cfg.DevicePinFor(hostname); ok && prev.Principal == "" && obs.Principal != "" {
			cfg.SetDevicePinFrom(hostname, prev.OrgID, prev.CloudGRPC, prev.AssetID, obs.Principal, cfg.PinSource(hostname))
			changed = true
		}
	case config.PinFirstUse, config.PinAdoptAsset:
		// PinAdoptAsset is a pin written before asset ids were recorded: org and
		// cloud already match, so this is a silent upgrade, not a challenge.
		cfg.SetDevicePin(hostname, obs.OrgID, cloud, obs.AssetID, obs.Principal)
		changed = true
	default: // config.PinMismatch
		prev, _ := cfg.DevicePinFor(hostname)
		details := fmt.Sprintf("Saved: organization %d via %s%s\nNow:   organization %d via %s%s",
			prev.OrgID, displayCloud(prev.CloudGRPC), assetSuffix(prev.AssetID),
			obs.OrgID, displayCloud(cloud), assetSuffix(obs.AssetID))
		if prev.Principal != "" || obs.Principal != "" {
			details += fmt.Sprintf("\nSaved principal: %s\nNow principal:   %s", prev.Principal, obs.Principal)
		}
		return false, agentdial.RefuseChangedIdentity(hostname, details, agentdial.SaveChangedIdentity(hostname, obs))
	}
	if recordTypedVMBarePin(cfg, bareKey, obs, cloud) {
		changed = true
	}
	return changed, nil
}

func evaluateObservedDevicePin(cfg *config.Config, hostname string, obs agentdial.ObservedIdentity, cloud string) config.PinVerdict {
	verdict := cfg.EvaluateDevicePin(hostname, obs.OrgID, cloud, obs.AssetID)
	if saved, ok := cfg.DevicePinFor(hostname); ok && saved.Principal != "" && obs.Principal != "" && saved.Principal != obs.Principal {
		// Old positive-org pins could carry an unpin key before they pinned
		// the asset itself. Keep that legacy adoption contract; UUID org-zero
		// pins must always preserve the complete principal, even before an
		// asset/device name has been backfilled.
		if obs.OrgID == 0 || verdict != config.PinAdoptAsset {
			return config.PinMismatch
		}
	}
	return verdict
}

// recordTypedVMBarePin records an identity just accepted under a running VM's
// vm:<name> key, for a connection typed at the VM's 127.0.0.1 forward, under
// bareKey — the bare 127.0.0.1 main judged and pinned that same typed
// connection under (see typedVMBarePinKey). Once the VM stops, pinKeyForAddr
// keys its address as the bare host again, and it is then as pinned as main
// left it. obs is what the connection proved; cloud is its organisation's
// cloud host.
//
// It never refuses — the connection's own key has already judged it, and a
// VM's key never consults the bare pin — and it writes exactly what main's
// connection wrote there, where main's would not have refused:
//
//   - no bare pin (first use), or an org-only bare pin in the same
//     organisation and cloud with a certificate naming its asset (adopt): the
//     observed identity is filed, as main's SetDevicePin filed it (an
//     adoptable pin is never cloud-sourced, so its source stays LAN);
//   - a pin that matches, or that names a different identity: nothing. It
//     keeps governing every other loopback port, and this address once the VM
//     stops, exactly as it did.
//
// So it never overwrites a pin naming another device and never moves or clears
// anything.
func recordTypedVMBarePin(cfg *config.Config, bareKey string, obs agentdial.ObservedIdentity, cloud string) bool {
	if bareKey == "" {
		return false
	}
	switch evaluateObservedDevicePin(cfg, bareKey, obs, cloud) {
	case config.PinFirstUse, config.PinAdoptAsset:
		cfg.SetDevicePin(bareKey, obs.OrgID, cloud, obs.AssetID, obs.Principal)
		return true
	default: // config.PinMatch, config.PinMismatch
		return false
	}
}

// challengeUnprovisionedDevice handles a connection with no verifiable identity
// at all. Only a hostname we have previously seen enrolled is challenged: for
// everything else, connecting to an unprovisioned device is the normal
// out-of-the-box flow.
//
// This case cannot be folded into EvaluateDevicePin — there is no observed
// identity to compare — but it is the same trust question, and it gets the same
// unconditional answer: the device that vouched for this hostname is not the one
// answering now, so the connection does not happen.
func challengeUnprovisionedDevice(cfg *config.Config, hostname string) error {
	prev, pinned := cfg.DevicePinFor(hostname)
	if !pinned {
		return nil
	}

	refusal := agentdial.RefuseDevicePinRefusal(agentdial.PinDiagnostic{
		Hostname: hostname,
		Heading:  fmt.Sprintf("Connection blocked: device %q has no enrolled identity.", hostname),
		Details: fmt.Sprintf("Saved: organization %d via %s%s\nNow:   unprovisioned (no mTLS)",
			prev.OrgID, displayCloud(prev.CloudGRPC), assetSuffix(prev.AssetID)),
		CheckLogin: true,
		Unenrolled: true,
	})
	refusal.Accept = agentdial.ForgetSavedIdentity(hostname)
	return refusal
}

func assetSuffix(assetID string) string {
	if assetID == "" {
		return ""
	}
	return fmt.Sprintf(", asset %s", assetID)
}
