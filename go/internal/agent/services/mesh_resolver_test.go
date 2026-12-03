package services

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap/zaptest"
)

func lanBrowse(devices ...models.LANDevice) func(context.Context) ([]models.LANDevice, error) {
	return func(context.Context) ([]models.LANDevice, error) { return devices, nil }
}

func mustDevice(t *testing.T, tenant, device string) meshid.Device {
	t.Helper()
	parsed, err := meshid.ParseDevice(mustTenant(t, tenant), device)
	if err != nil {
		t.Fatalf("parsing fixture device: %v", err)
	}
	return parsed
}

func mustTenant(t *testing.T, tenant string) meshid.Tenant {
	t.Helper()
	parsed, err := meshid.ParseTenant(tenant)
	if err != nil {
		t.Fatalf("parsing fixture tenant: %v", err)
	}
	return parsed
}

func TestLegacyResolverPrefersExistingLANBinding(t *testing.T) {
	roster := provisionedRoster(t)
	roster.applyResponse(roster.generation, &cloudpbv2.GetMeshRosterResponse{
		OrgSlug: "acme",
		Entries: []*cloudpbv2.MeshRosterEntry{{Name: "brave-dolphin", AssetId: rosterAssetA}},
	})
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse(models.LANDevice{
		MeshName:     "Brave Dolphin",
		PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB),
	}))
	r.SetMeshSnapshot(func() localmesh.NodeSnapshot {
		return namedMeshSnapshot(t, map[string]string{rosterDevice: "brave-dolphin"})
	})
	got, ok := r.Resolve("brave-dolphin")
	if !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("mDNS hit = %v,%v want the LAN device principal", got, ok)
	}
}

func TestResolverIgnoresForeignTenantOnLAN(t *testing.T) {
	roster := provisionedRoster(t)
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse(models.LANDevice{
		MeshName:     "brave-dolphin",
		PrincipalURI: certs.DeviceSPIFFEURI(rosterOtherTenant, rosterDeviceB),
	}))
	if _, ok := r.Resolve("brave-dolphin"); ok {
		t.Fatal("must not resolve a same-named device from another tenant on the LAN")
	}
}

// TestResolverFallsBackToRosterWithDeviceUUIDs proves the off-LAN half hands
// through the Cloud v2 device UUID unchanged. A roster row with no device
// UUID carries no mesh identity and resolves to nothing rather than an
// invented identity.
func TestResolverFallsBackToRosterWithDeviceUUIDs(t *testing.T) {
	roster := provisionedRoster(t)
	roster.applyResponse(roster.generation, &cloudpbv2.GetMeshRosterResponse{
		OrgSlug: "acme",
		Entries: []*cloudpbv2.MeshRosterEntry{
			{Name: "calm-otter", AssetId: rosterAssetB},
			{Name: "legacy-box", AssetId: "42"},
		},
	})
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse())
	got, ok := r.Resolve("calm-otter")
	if !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("roster fallback = %v,%v want device %s", got, ok, rosterDeviceB)
	}
	if got.MeshAddress() != mustDevice(t, rosterTenant, rosterDeviceB).MeshAddress() {
		t.Fatal("resolved device must carry the deterministic mesh address")
	}
	if _, ok := r.Resolve("legacy-box"); ok {
		t.Fatal("roster row without a device UUID must not resolve")
	}
}

func TestResolverAmbiguousDifferentDevicesOnLAN(t *testing.T) {
	roster := provisionedRoster(t)
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse(
		models.LANDevice{MeshName: "brave-dolphin", PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDevice)},
		models.LANDevice{MeshName: "brave dolphin", PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB)},
	))
	if _, ok := r.Resolve("brave-dolphin"); ok {
		t.Fatal("two different LAN devices sharing a name must not resolve")
	}
}

func TestLegacyResolverFallsBackToRosterOnLANCollision(t *testing.T) {
	roster := provisionedRoster(t)
	roster.applyResponse(roster.generation, &cloudpbv2.GetMeshRosterResponse{
		Entries: []*cloudpbv2.MeshRosterEntry{{Name: "brave-dolphin", AssetId: rosterAssetA}},
	})
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse(
		models.LANDevice{MeshName: "brave-dolphin", PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDevice)},
		models.LANDevice{MeshName: "brave dolphin", PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB)},
	))
	got, ok := r.Resolve("brave-dolphin")
	if !ok || got != mustDevice(t, rosterTenant, rosterDevice) {
		t.Fatalf("roster fallback = %v,%v want the Cloud device principal", got, ok)
	}
}

func TestResolverSameDeviceRepeatedNotAmbiguous(t *testing.T) {
	roster := provisionedRoster(t)
	device := certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB)
	r := NewMeshResolver(zaptest.NewLogger(t), roster, lanBrowse(
		models.LANDevice{MeshName: "brave-dolphin", PrincipalURI: device},
		models.LANDevice{MeshName: "brave-dolphin", PrincipalURI: device},
	))
	got, ok := r.Resolve("brave-dolphin")
	if !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("repeated sighting = %v,%v want one device", got, ok)
	}
}

// TestResolverUpdateIdentityReachesFilter proves the tenant filter follows the
// roster's provisioned identity: an unenrolled device has no tenant to filter
// LAN sightings by, and provisioning mid-flight re-scopes resolution without
// rebuilding the resolver.
func TestResolverUpdateIdentityReachesFilter(t *testing.T) {
	unenrolled := NewMeshRoster(zaptest.NewLogger(t), "", "", "", "")
	r := NewMeshResolver(zaptest.NewLogger(t), unenrolled, lanBrowse(models.LANDevice{
		MeshName:     "brave-dolphin",
		PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB),
	}))
	if _, ok := r.Resolve("brave-dolphin"); ok {
		t.Fatal("unenrolled device must not trust an unfiltered LAN sighting")
	}
	certPEM, keyPEM := deviceIdentityCertPEM(t, rosterTenant, rosterDevice)
	unenrolled.UpdateIdentity("", certPEM, keyPEM, "")
	got, ok := r.Resolve("brave-dolphin")
	if !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("after provisioning = %v,%v want the tenant device", got, ok)
	}
}

func TestResolverBrowseErrorFallsBackToRoster(t *testing.T) {
	roster := provisionedRoster(t)
	roster.applyResponse(roster.generation, &cloudpbv2.GetMeshRosterResponse{
		OrgSlug: "acme",
		Entries: []*cloudpbv2.MeshRosterEntry{{Name: "calm-otter", AssetId: rosterAssetB}},
	})
	broken := func(context.Context) ([]models.LANDevice, error) { return nil, errors.New("mdns down") }
	r := NewMeshResolver(zaptest.NewLogger(t), roster, broken)
	got, ok := r.Resolve("calm-otter")
	if !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("browse failure fallback = %v,%v want roster entry", got, ok)
	}
}

func TestLegacyResolverKeepsConfirmedLANNamesAtDeadline(t *testing.T) {
	roster := provisionedRoster(t)
	r := NewMeshResolver(zaptest.NewLogger(t), roster, func(context.Context) ([]models.LANDevice, error) {
		return []models.LANDevice{{
			MeshName:     "install-name",
			CloudName:    "cloud-name",
			PrincipalURI: certs.DeviceSPIFFEURI(rosterTenant, rosterDeviceB),
		}}, context.DeadlineExceeded
	})
	if got, ok := r.Resolve("install-name"); !ok || got != mustDevice(t, rosterTenant, rosterDeviceB) {
		t.Fatalf("legacy LAN lookup at browse deadline = %v,%v", got, ok)
	}
	if _, ok := r.Resolve("cloud-name"); ok {
		t.Fatal("the new Cloud TXT field displaced the local legacy name")
	}
}

// TestResolverKnownDevices proves a device is known only on authenticated
// evidence: a Cloud roster entry or a currently admitted signed manifest.
func TestResolverKnownDevices(t *testing.T) {
	roster := provisionedRoster(t)
	r := NewMeshResolver(zaptest.NewLogger(t), roster, func(context.Context) ([]models.LANDevice, error) {
		t.Fatal("a LAN sighting must not make a device known")
		return nil, nil
	})
	inRoster, inDirectory := mustDevice(t, rosterTenant, rosterDevice), mustDevice(t, rosterTenant, rosterDeviceB)
	if r.Known(inRoster) || r.Known(inDirectory) {
		t.Fatal("device known without a roster entry or signed manifest")
	}

	roster.applyResponse(roster.generation, &cloudpbv2.GetMeshRosterResponse{
		Entries: []*cloudpbv2.MeshRosterEntry{{Name: "jetson", AssetId: rosterDevice}},
	})
	// The manifest carries no name: being known does not depend on one.
	snapshot := namedMeshSnapshot(t, map[string]string{rosterDeviceB: ""})
	r.SetMeshSnapshot(func() localmesh.NodeSnapshot { return snapshot })
	if !r.Known(inRoster) {
		t.Fatal("Cloud roster device is not known")
	}
	if !r.Known(inDirectory) {
		t.Fatal("signed directory device is not known")
	}
	for _, foreign := range []string{rosterDevice, rosterDeviceB} {
		if r.Known(mustDevice(t, rosterOtherTenant, foreign)) {
			t.Fatalf("device %s of another tenant is known", foreign)
		}
	}

	snapshot.Devices[0].Withdraw = true
	if r.Known(inDirectory) {
		t.Fatal("withdrawn manifest still makes its device known")
	}
}
