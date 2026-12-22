package commands

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// Tests can supply an observation without a live TLS handshake.
var observeDeviceIdentityFn = agentdial.ObserveDeviceIdentity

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

func enforceDeviceIdentity(hostname string, obs agentdial.ObservedIdentity) error {
	return enforceDeviceIdentityAt(hostname, "", obs)
}

func enforceDeviceIdentityAt(hostname, bareKey string, obs agentdial.ObservedIdentity) error {
	return agentdial.EnforceIdentityAt(hostname, bareKey, obs, func(keys []string, err error) {
		fmt.Fprint(os.Stderr, unrecordedIdentityWarning(hostname, keys, err))
	})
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
