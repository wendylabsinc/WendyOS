package discovery

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discoverycache"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

const (
	identityTestDevice    = "606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	identityTestTenant    = "5c9e14bb-49c0-4178-9cc5-493a151f9885"
	identityTestPrincipal = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
	// identityTestOther is a different device in the same tenant.
	identityTestOther = "spiffe://wendy.sh/tenant/5c9e14bb-49c0-4178-9cc5-493a151f9885/device/b5a79917-b8aa-4443-b243-bbb5b8925323"
	// identityTestMoved is the same device enrolled in another tenant.
	identityTestMoved = "spiffe://wendy.sh/tenant/7d2c1f00-1a2b-4c3d-8e4f-5a6b7c8d9e0f/device/606f284d-a8ea-46ba-9e4e-a6403c839c8b"
)

// verifyingProber answers like an agent whose TLS handshake proved principal
// ("" for a probe that proved nothing).
func verifyingProber(principal string) LANProber {
	return func(_ context.Context, dev models.LANDevice) (models.LANDevice, error) {
		dev.AgentVersion = "2026.12.07"
		dev.IsMTLS = true
		dev.PrincipalURI, dev.TenantUUID = principal, ""
		if d, err := meshid.DeviceFromPrincipal(principal); err == nil {
			dev.TenantUUID = d.Tenant().String()
		}
		return dev, nil
	}
}

// waitEvent returns the first event that satisfies want. It fails the test
// after 5s, so a regression reports itself instead of hanging the package.
func waitEvent(t *testing.T, events <-chan LANEvent, what string, want func(LANEvent) bool) LANEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("stream closed while waiting for %s", what)
			}
			if want(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func probed(ev LANEvent) bool { return ev.Probed }

// cachedRowIdentity runs one session over a single cached row and returns the
// identity the probe confirmation carries.
func cachedRowIdentity(t *testing.T, entry discoverycache.Entry, prober LANProber) models.LANDevice {
	t.Helper()
	path := filepath.Join(t.TempDir(), "devices.json")
	seedCache(t, path, entry)
	fb := newFakeBackend() // multicast never arrives
	useStreamSeams(t, fb.fn, cacheLoaderFor(path))
	events, _ := startStream(t, StreamOptions{UseCache: true, Prober: prober})
	return waitEvent(t, events, "the probe confirmation", probed).Device
}

func cachedRow(id string) discoverycache.Entry {
	return discoverycache.Entry{ID: id, DisplayName: "Rpi5 Bk", Hostname: "rpi5-bk.local", IP: "192.168.20.61", Port: 50052}
}

// A row rebuilt from the cache advertises no identity: the one TLS proved is
// what lets the device's Wendy Net sighting join the row.
func TestStreamProbeGivesCachedRowItsVerifiedIdentity(t *testing.T) {
	dev := cachedRowIdentity(t, cachedRow(identityTestDevice), verifyingProber(identityTestPrincipal))
	if dev.PrincipalURI != identityTestPrincipal || dev.TenantUUID != identityTestTenant {
		t.Fatalf("identity = %q/%q, want the proven %q/%q", dev.PrincipalURI, dev.TenantUUID, identityTestPrincipal, identityTestTenant)
	}
}

// When the cached row's address now answers as another device (the IP was
// reassigned), that device's identity must not be stamped on the row.
func TestStreamProbeIgnoresIdentityOfAnotherDevice(t *testing.T) {
	dev := cachedRowIdentity(t, cachedRow(identityTestDevice), verifyingProber(identityTestOther))
	if dev.PrincipalURI != "" || dev.TenantUUID != "" {
		t.Fatalf("row took another device's identity %q/%q", dev.PrincipalURI, dev.TenantUUID)
	}
}

// A row keyed by hostname (minted by a connect) names no device, so nothing
// ties a proof to it.
func TestStreamHostnameRowTakesNoProof(t *testing.T) {
	entry := cachedRow("rpi5-bk.local")
	entry.DisplayName = "rpi5-bk.local"
	dev := cachedRowIdentity(t, entry, verifyingProber(identityTestPrincipal))
	if dev.PrincipalURI != "" {
		t.Fatalf("hostname row took the proof %q", dev.PrincipalURI)
	}
}

// A row that advertises an identity keeps it, whatever the probe proved:
// rows that already carry one behave exactly as before.
func TestStreamAdvertisedIdentityWins(t *testing.T) {
	for _, tc := range []struct{ name, proof string }{
		{"proof of the row's own id", identityTestPrincipal},
		{"proof of another device", identityTestOther},
		{"no proof", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "devices.json")
			fb := newFakeBackend()
			useStreamSeams(t, fb.fn, cacheLoaderFor(path))
			events, _ := startStream(t, StreamOptions{UseCache: true, Prober: verifyingProber(tc.proof)})

			svc := wendyService(identityTestDevice, "Rpi5 Bk", "rpi5-bk.local", "192.168.20.61", 50052)
			svc.TXTRecords["principal"] = identityTestMoved
			fb.emit(t, svc)

			ev := waitEvent(t, events, "the probe confirmation", probed)
			if ev.Device.PrincipalURI != identityTestMoved {
				t.Fatalf("principal = %q, want the advertised %q", ev.Device.PrincipalURI, identityTestMoved)
			}
		})
	}
}

// An agent that advertises no principal re-announces itself every sweep; the
// identity its probe proved must survive that, or the row splits from its
// Wendy Net sighting again.
func TestStreamProvenIdentitySurvivesReannouncement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	fb := newFakeBackend()
	useStreamSeams(t, fb.fn, cacheLoaderFor(path))
	events, _ := startStream(t, StreamOptions{UseCache: true, Prober: verifyingProber(identityTestPrincipal)})

	fb.emit(t, wendyService(identityTestDevice, "Rpi5 Bk", "rpi5-bk.local", "192.168.20.61", 50052))
	waitEvent(t, events, "the probe confirmation", probed)
	fb.emit(t, wendyService(identityTestDevice, "Rpi5 Bench", "rpi5-bk.local", "192.168.20.61", 50052))

	ev := waitEvent(t, events, "the renamed sighting", func(ev LANEvent) bool { return ev.Device.DisplayName == "Rpi5 Bench" })
	if ev.Device.PrincipalURI != identityTestPrincipal {
		t.Fatalf("re-announcement dropped the proven identity: %q", ev.Device.PrincipalURI)
	}
}

// Once the device advertises an identity, the advertisement takes over from
// the proof, as for any advertising row.
func TestStreamLaterAdvertisementTakesOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	fb := newFakeBackend()
	useStreamSeams(t, fb.fn, cacheLoaderFor(path))
	events, _ := startStream(t, StreamOptions{UseCache: true, Prober: verifyingProber(identityTestPrincipal)})

	fb.emit(t, wendyService(identityTestDevice, "Rpi5 Bk", "rpi5-bk.local", "192.168.20.61", 50052))
	waitEvent(t, events, "the probe confirmation", probed)
	svc := wendyService(identityTestDevice, "Rpi5 Bench", "rpi5-bk.local", "192.168.20.61", 50052)
	svc.TXTRecords["principal"] = identityTestMoved
	fb.emit(t, svc)

	ev := waitEvent(t, events, "the renamed sighting", func(ev LANEvent) bool { return ev.Device.DisplayName == "Rpi5 Bench" })
	if ev.Device.PrincipalURI != identityTestMoved {
		t.Fatalf("principal = %q, want the newly advertised %q", ev.Device.PrincipalURI, identityTestMoved)
	}
}

// A proof stands until a later probe replaces it: a move keeps the row's
// identity, and the probe at the new address decides (here it answers as
// another device, so the row is left with none).
func TestStreamLaterProbeReplacesTheProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	fb := newFakeBackend()
	useStreamSeams(t, fb.fn, cacheLoaderFor(path))
	release := make(chan struct{})
	var calls atomic.Int32
	prober := func(ctx context.Context, dev models.LANDevice) (models.LANDevice, error) {
		if calls.Add(1) == 1 {
			return verifyingProber(identityTestPrincipal)(ctx, dev)
		}
		select { // hold the re-probe so the move's own update is seen first
		case <-release:
		case <-ctx.Done():
			return dev, ctx.Err()
		}
		return verifyingProber(identityTestOther)(ctx, dev)
	}
	events, _ := startStream(t, StreamOptions{UseCache: true, Prober: prober})

	fb.emit(t, wendyService(identityTestDevice, "Rpi5 Bk", "rpi5-bk.local", "192.168.20.61", 50052))
	waitEvent(t, events, "the probe confirmation", probed)
	fb.emit(t, wendyService(identityTestDevice, "Rpi5 Bk", "rpi5-bk.local", "192.168.20.77", 50052))

	moved := waitEvent(t, events, "the move", func(ev LANEvent) bool { return ev.Device.IPAddress == "192.168.20.77" })
	if moved.Device.PrincipalURI != identityTestPrincipal {
		t.Fatalf("move dropped the identity before any re-probe: %q", moved.Device.PrincipalURI)
	}
	close(release)
	reprobed := waitEvent(t, events, "the re-probe", probed)
	if reprobed.Device.PrincipalURI != "" {
		t.Fatalf("re-probe answered as another device but the row kept %q", reprobed.Device.PrincipalURI)
	}
}
