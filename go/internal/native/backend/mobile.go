package backend

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

// SetMobileState is serialized separately from ordinary operations so it can
// cancel pending dials and drain a broker even while discovery is waiting on it.
// Account changes invalidate all old device handles, not just the mesh picker.
func (b *Backend) SetMobileState(active bool, account, organization string) error {
	b.mobileMu.Lock()
	defer b.mobileMu.Unlock()
	scope := account + "\x00" + organization
	changed := scope != b.mobileScope
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if !active || changed {
		b.deviceWiFiReset(true)
		b.previewsReset(true)
		b.recordings.setActive(false)
		b.tunnelSession.SetActive(false)
		b.resetNearbyDiscovery(true)
		b.galleryReset(true)
		b.cancelOperation()
		b.ReserveConnection()
		// Retire device streams while their packet carrier can still deliver
		// TCP/TLS closure. Stopping the router first strands remote sessions.
		b.mu.Lock()
		b.disconnect()
		b.mu.Unlock()
		if err := sessionbroker.SetEmbeddedActive(ctx, false); err != nil {
			return err
		}
	}
	// A browser callback can finish while paused. Commit the new default
	// after draining the old scope, keeping the broker suspended until resume.
	if (active || changed) && account != "" {
		if err := savedaccount.SelectMobile(account, organization); err != nil {
			return err
		}
	}
	b.mobileScope = scope
	err := sessionbroker.SetEmbeddedActive(ctx, active && account != "")
	if err == nil && active && account != "" {
		b.tunnelSession.SetActive(true)
		b.gallery.mu.Lock()
		b.gallery.blocked = false
		b.gallery.mu.Unlock()
	}
	if err == nil && active {
		b.deviceWiFi.mu.Lock()
		b.deviceWiFi.blocked = false
		b.deviceWiFi.mu.Unlock()
		b.previews.mu.Lock()
		b.previews.blocked = false
		b.previews.mu.Unlock()
		b.allowNearbyDiscovery()
	}
	if err == nil {
		b.recordings.setActive(active)
	}
	return err
}

func (b *Backend) MobileMeshSummary() (string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return meshstatus.Summary(ctx)
}
