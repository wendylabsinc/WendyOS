// Package meshhost configures process ownership of the Wendy mesh broker.
package meshhost

import (
	"context"
	"errors"
	"os"
	"runtime"

	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// Configure selects an in-process broker when the host has no bundled
// executable. An explicitly supplied broken helper must still be reported.
// Call once before starting discovery. Embedded hosts own the broker lifetime.
func Configure(helper string) error {
	if helper == "" || runtime.GOOS == "ios" || runtime.GOOS == "android" {
		sessionbroker.EnableEmbeddedHost()
		return nil
	}
	info, err := os.Stat(helper)
	if err != nil {
		return err
	}
	if info.IsDir() || info.Mode()&0111 == 0 {
		return errors.New("bundled Wendy CLI is not executable")
	}
	sessionbroker.HelperExecutable = func() (string, error) { return helper, nil }
	return nil
}

// SetActive drains embedded sessions on suspension or an account switch.
// It does not stop another application's detached broker.
func SetActive(ctx context.Context, active bool) error {
	return sessionbroker.SetEmbeddedActive(ctx, active)
}

// SetVPNOwned(ctx, true) drains the app's embedded broker. Wait for it to
// return successfully before starting a separate VPN owner. The app cannot
// start sessions while the VPN owns the broker, even in the foreground.
// After the VPN stops, SetVPNOwned(ctx, false) allows new sessions only
// when the app is active.
func SetVPNOwned(ctx context.Context, owned bool) error {
	return sessionbroker.SetEmbeddedVPNOwned(ctx, owned)
}
