package agentdial

import (
	"errors"
	"fmt"
	"maps"
	"sort"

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

// ObserveDeviceIdentity reads what conn proved about the device it reached.
func ObserveDeviceIdentity(conn *grpcclient.AgentConnection) ObservedIdentity {
	if conn == nil || !conn.IsMTLS || conn.CertInfo == nil {
		return ObservedIdentity{}
	}
	obs := ObservedIdentity{MTLS: true, OrgID: conn.CertInfo.OrganizationID}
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

// EnforcePinAt checks the authenticated peer against the saved device binding.
// The caller must close a refused connection. Pass the user's original dial
// address to record the additional bare pin for a typed loopback VM forward,
// or an empty string for a connection without a typed address.
func EnforcePinAt(hostname, dialAddr string, conn *grpcclient.AgentConnection) error {
	if conn == nil || hostname == "" {
		return nil
	}
	return EnforceIdentityAt(hostname, TypedVMBarePinKey(hostname, dialAddr), ObserveDeviceIdentity(conn), nil)
}

// EnforceIdentityAt checks a verified observation and records it on first use.
// Mismatches are returned to the caller and never prompt here. If another
// process holds the config lock, readable pins are still enforced. The optional
// unrecorded callback receives the keys that could not be saved.
func EnforceIdentityAt(hostname, bareKey string, obs ObservedIdentity, unrecorded func(keys []string, err error)) error {
	var refusal error
	judged := false
	// Under the config lock so a pin recorded here cannot be reverted by, or
	// revert, another wendy process's concurrent write.
	updateErr := config.Update(func(cfg *config.Config) (bool, error) {
		judged = true
		changed, err := ApplyDeviceIdentity(cfg, hostname, bareKey, obs)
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
	changed, refusal := ApplyDeviceIdentity(cfg, hostname, bareKey, obs)
	switch decideFallbackAction(updateErr, changed, refusal) {
	case fallbackWarnUnrecorded:
		// Another wendy process holds config.lock — hung, or just busy. Writing
		// without the lock risks reverting that process's own change, so this
		// verdict is judged but never recorded here. Say so, naming every key
		// it would have written: without a warning, the next connection there
		// would silently treat this as a first use (or a swap) all over again.
		if unrecorded != nil {
			unrecorded(UnrecordedPinKeys(before, cfg.DevicePins), updateErr)
		}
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

// UnrecordedPinKeys lists, sorted, the pin keys a verdict changed in after
// that are not so in before: what the lock fallback judged but could not
// record.
func UnrecordedPinKeys(before, after map[string]config.DevicePin) []string {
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

// fallbackAction is what EnforceIdentityAt's read-only fallback does with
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

// decideFallbackAction chooses what EnforceIdentityAt's read-only fallback
// does with ApplyDeviceIdentity's verdict, given the error config.Update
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

// ApplyDeviceIdentity is EnforceIdentityAt's decision, made against cfg and
// recorded into it. changed reports whether cfg must be saved; refusal is the
// error to return when the device must not be used (cfg is then unchanged).
//
// The decision is made under hostname alone. An accepted mTLS judgement then
// also records the identity under bareKey, when there is one — which can only
// add a pin or adopt an asset, never refuse (see recordTypedVMBarePin).
func ApplyDeviceIdentity(cfg *config.Config, hostname, bareKey string, obs ObservedIdentity) (changed bool, refusal error) {
	if obs.IdentityErr != nil {
		return false, obs.IdentityErr
	}
	if !obs.MTLS {
		return false, challengeUnprovisionedDevice(cfg, hostname)
	}

	cloud := CloudGRPCForIdentity(cfg, obs)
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
		return false, RefuseChangedIdentity(hostname, details, SaveChangedIdentity(hostname, obs))
	}
	if recordTypedVMBarePin(cfg, bareKey, obs, cloud) {
		changed = true
	}
	return changed, nil
}

func evaluateObservedDevicePin(cfg *config.Config, hostname string, obs ObservedIdentity, cloud string) config.PinVerdict {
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
func recordTypedVMBarePin(cfg *config.Config, bareKey string, obs ObservedIdentity, cloud string) bool {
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

	refusal := RefuseDevicePinRefusal(PinDiagnostic{
		Hostname: hostname,
		Heading:  fmt.Sprintf("Connection blocked: device %q has no enrolled identity.", hostname),
		Details: fmt.Sprintf("Saved: organization %d via %s%s\nNow:   unprovisioned (no mTLS)",
			prev.OrgID, displayCloud(prev.CloudGRPC), assetSuffix(prev.AssetID)),
		CheckLogin: true,
		Unenrolled: true,
	})
	refusal.Accept = ForgetSavedIdentity(hostname)
	return refusal
}

func assetSuffix(assetID string) string {
	if assetID == "" {
		return ""
	}
	return fmt.Sprintf(", asset %s", assetID)
}
