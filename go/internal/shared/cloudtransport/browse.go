package cloudtransport

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentroute"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/tunnelsession"
)

const cloudLANBrowseTimeout = 750 * time.Millisecond

func (c Client) stream(ctx context.Context, opts discovery.StreamOptions) <-chan discovery.LANEvent {
	if c.LANStream != nil {
		return c.LANStream(ctx, opts)
	}
	return discovery.StreamLAN(ctx, opts)
}

// BrowseDone reports when a started parallel browse has completed.
func BrowseDone(ctx context.Context) <-chan struct{} {
	if browse, ok := ctx.Value(cloudLANBrowseKey{}).(*cloudLANBrowse); ok {
		return browse.done
	}
	return nil
}

// StartLANBrowse overlaps local discovery with a Cloud selection.
func StartLANBrowse(ctx context.Context) (context.Context, context.CancelFunc) {
	return Client{}.StartLANBrowse(ctx)
}

type cloudLANBrowseKey struct{}

type cloudLANBrowse struct {
	done    chan struct{}
	updated chan struct{}
	mu      sync.Mutex
	devices []models.LANDevice
}

// StartLANBrowse browses while Cloud resolves the selection. These are only routing hints;
// localCloudCandidates filters them after Cloud supplies the expected identity.
// Keep the browse deadline separate from the connection's lifetime.
func (c Client) StartLANBrowse(ctx context.Context) (context.Context, context.CancelFunc) {
	if tunnelsession.TunnelOnly(ctx) {
		// A tunnel-only connection never uses LAN candidates.
		return ctx, func() {}
	}
	browseCtx, cancel := context.WithTimeout(ctx, cloudLANBrowseTimeout)
	browse := &cloudLANBrowse{done: make(chan struct{}), updated: make(chan struct{}, 1)}
	stream := c.stream(browseCtx, discovery.StreamOptions{UseCache: true})
	go func() {
		defer close(browse.done)
		defer cancel()
		for event := range stream {
			if event.Kind == discovery.LANFound || event.Kind == discovery.LANUpdated {
				browse.mu.Lock()
				browse.devices = append(browse.devices, event.Device)
				browse.mu.Unlock()
				select {
				case browse.updated <- struct{}{}:
				default:
				}
			}
		}
	}()
	return context.WithValue(ctx, cloudLANBrowseKey{}, browse), func() {
		cancel()
		<-browse.done
	}
}

// seen offers each sighting collected so far, without waiting for more.
func (b *cloudLANBrowse) seen(accept func(models.LANDevice)) {
	b.mu.Lock()
	devices := slices.Clone(b.devices)
	b.mu.Unlock()
	for _, device := range devices {
		accept(device)
	}
}

// Reuse already collected results, or wait only until a matching sighting or
// the original browse deadline. A fast roster need not wait for a full scan.
func (b *cloudLANBrowse) visit(ctx context.Context, accept func(models.LANDevice) bool) {
	seen, finished := 0, false
	for {
		b.mu.Lock()
		devices := b.devices[seen:]
		seen = len(b.devices)
		b.mu.Unlock()
		for _, device := range devices {
			if accept(device) {
				return
			}
		}
		if finished {
			return
		}
		select {
		case <-b.done:
			finished = true // Read any final sightings before returning.
		case <-b.updated:
		case <-ctx.Done():
			return
		}
	}
}

// Discovery names and IPs are routing hints only. Every attempted address must
// prove the exact Cloud-selected identity over mTLS, including PKI name bindings.
func (c Client) LocalCandidates(ctx context.Context, asset Asset, expected certs.WendyIdentity) []string {
	var addresses []string
	add := func(ip string, port int, iface string) {
		for _, address := range agentroute.Addresses(ip, port, iface, discovery.OnLink, agentroute.Interface) {
			if len(addresses) >= agentroute.CandidateLimit {
				return
			}
			duplicate := false
			for _, existing := range addresses {
				if existing == address {
					duplicate = true
					break
				}
			}
			if !duplicate {
				addresses = append(addresses, address)
			}
		}
	}
	matches := func(id, name, hostname string) bool {
		return id == expected.IdentityKey() || id == expected.EntityID || id == asset.key() ||
			(name != "" && name == asset.name()) ||
			(hostname != "" && strings.TrimSuffix(strings.TrimSuffix(hostname, "."), ".local") == expected.EntityID)
	}
	addDevice := func(d models.LANDevice) {
		if d.IsMTLS && (matches(d.ID, d.DisplayName, d.Hostname) || matches(models.CanonicalDevicePrincipal(d.PrincipalURI), d.DisplayName, d.Hostname)) {
			add(d.IPAddress, d.Port, d.NetworkInterface)
		}
	}
	// Reserve room for the Cloud hint before cached aliases fill the bounded list.
	add(asset.address(), 0, "")
	if cache, err := discoverycache.Load(); err == nil {
		for _, e := range cache.Fresh(time.Now()) {
			if e.MTLS && matches(e.ID, e.DisplayName, e.Hostname) {
				add(e.IP, e.Port, e.InterfaceName)
			}
		}
	}
	browse, browsing := ctx.Value(cloudLANBrowseKey{}).(*cloudLANBrowse)
	if len(addresses) != 0 {
		// The hint and cache can be stale after a DHCP change. Add what the
		// parallel browse has already seen, without waiting for more.
		if browsing {
			browse.seen(addDevice)
		}
		return addresses
	}
	if browsing {
		browse.visit(ctx, func(d models.LANDevice) bool {
			addDevice(d)
			return len(addresses) != 0
		})
		return addresses
	}
	// On a cold launch the background browse may not have populated the cache.
	browseCtx, cancel := context.WithTimeout(ctx, cloudLANBrowseTimeout)
	defer cancel()
	for event := range c.stream(browseCtx, discovery.StreamOptions{UseCache: true}) {
		if event.Kind != discovery.LANFound && event.Kind != discovery.LANUpdated {
			continue
		}
		addDevice(event.Device)
		if len(addresses) != 0 {
			return addresses
		}
	}
	return addresses
}
