package privateconnect

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/privatealias"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

const privateAliasTenant = "11111111-1111-4111-8111-111111111111"
const privateAliasOtherTenant = "99999999-9999-4999-8999-999999999999"
const privateAliasDevice = "22222222-2222-4222-8222-222222222222"
const privateAliasOtherDevice = "33333333-3333-4333-8333-333333333333"

func privateAliasTestAuth() config.AuthConfig {
	return config.AuthConfig{Name: "default", CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + privateAliasTenant + "/operator/44444444-4444-4444-8444-444444444444"}}}
}

func privateAliasTestDevice(t *testing.T, id string) meshid.Device {
	t.Helper()
	tenant, err := meshid.ParseTenant(privateAliasTenant)
	if err != nil {
		t.Fatal(err)
	}
	device, err := meshid.ParseDevice(tenant, id)
	if err != nil {
		t.Fatal(err)
	}
	return device
}

func privateAliasTestLAN(id, name string) models.LANDevice {
	return models.LANDevice{PrincipalURI: certs.DeviceSPIFFEURI(privateAliasTenant, id), TenantUUID: privateAliasTenant, MeshName: name, CloudName: name, IPAddress: "192.0.2.10", Port: 50052, IsMTLS: true}
}

func privateAliasTestCloud(id, name string) *cloudpbv2.Asset {
	return &cloudpbv2.Asset{Id: id, Name: name, OrganizationId: privateAliasTenant}
}

func privateAliasTestMesh(t *testing.T, id, name string) sessionbroker.OperatorDirectory {
	t.Helper()
	device := privateAliasTestDevice(t, id)
	return sessionbroker.OperatorDirectory{State: "ready", Captured: time.Now().UnixMilli(), Devices: []sessionbroker.OperatorTargetInfo{{Selector: sessionbroker.MeshSelector(device), Principal: device.Principal(), Tenant: privateAliasTenant, Device: id, Name: name, Expires: time.Now().Add(time.Minute).UnixMilli()}}}
}

func TestPrivateDeviceAliasParsing(t *testing.T) {
	for _, tc := range []struct {
		input          string
		matched, valid bool
		label, uuid    string
	}{
		{"Jetson--A.WENDY.INTERNAL.", true, true, "jetson--a", ""},
		{"device-" + privateAliasDevice + ".wendy.internal", true, true, "device-" + privateAliasDevice, privateAliasDevice},
		{"device-not-a-uuid.wendy.internal", true, true, "device-not-a-uuid", ""},
		{"jetson.mesh.wendy.internal", false, false, "", ""},
		{"jetson.local", false, false, "", ""},
		{"jetson.wendy.internal:50052", true, false, "", ""},
		{"a.b.wendy.internal", true, false, "", ""},
		{"wendy.internal", true, false, "", ""},
		{"Kitchen.wendy.internal", true, false, "", ""},
		{strings.Repeat("a", 64) + ".wendy.internal", true, false, "", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, matched, err := privatealias.Parse(tc.input)
			if matched != tc.matched || tc.matched && (err == nil) != tc.valid {
				t.Fatalf("parse=%+v,%v,%v", got, matched, err)
			}
			if tc.valid && (got.Label != tc.label || got.UUID != tc.uuid) {
				t.Fatalf("parse=%+v", got)
			}
		})
	}
}

func TestPrivateDeviceAliasLANBrowseRetainsConfirmedRowsOnTimeout(t *testing.T) {
	device := privateAliasTestLAN(privateAliasDevice, "jetson")
	for _, tc := range []struct {
		name string
		err  error
		keep bool
	}{
		{"complete", nil, true},
		{"deadline", context.DeadlineExceeded, true},
		{"canceled", context.Canceled, true},
		{"discovery failure", errors.New("cannot browse mDNS"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collect := func(_ context.Context, opts discovery.StreamOptions, timeout time.Duration) ([]models.LANDevice, error) {
				if opts.Prober != nil || opts.UseCache || timeout != 3*time.Second {
					t.Fatalf("alias discovery must collect raw live sightings: %+v timeout=%v", opts, timeout)
				}
				return []models.LANDevice{device}, tc.err
			}
			got, err := browseLAN(context.Background(), collect)
			if tc.keep {
				if err != nil || !reflect.DeepEqual(got, []models.LANDevice{device}) {
					t.Fatalf("confirmed sighting lost: rows=%+v err=%v", got, err)
				}
			} else if !errors.Is(err, tc.err) || len(got) != 0 {
				t.Fatalf("unexpected discovery failure accepted: rows=%+v err=%v", got, err)
			}
		})
	}
}

func TestPrivateDeviceAliasIdentitySources(t *testing.T) {
	tenant, _ := meshid.ParseTenant(privateAliasTenant)
	uuidAlias, _, _ := privatealias.Parse("device-" + privateAliasDevice + ".wendy.internal")
	friendly, _, _ := privatealias.Parse("jetson.wendy.internal")
	expected := &certs.WendyIdentity{TenantUUID: privateAliasTenant, EntityType: certs.EntityAsset, EntityID: privateAliasDevice, Principal: certs.DeviceSPIFFEURI(privateAliasTenant, privateAliasDevice)}
	for _, tc := range []struct {
		name      string
		alias     privatealias.Alias
		expected  *certs.WendyIdentity
		sources   sightings
		wantID    string
		wantError string
	}{
		{name: "UUID uses LAN without Cloud", alias: uuidAlias, sources: sightings{lan: []models.LANDevice{privateAliasTestLAN(privateAliasDevice, "unrelated")}, cloudErr: errors.New("offline")}, wantID: privateAliasDevice},
		{name: "friendly LAN alone cannot establish identity", alias: friendly, sources: sightings{lan: []models.LANDevice{privateAliasTestLAN(privateAliasDevice, "jetson")}}, wantError: "LAN discovery alone"},
		{name: "saved friendly binding works offline LAN", alias: friendly, expected: expected, sources: sightings{lan: []models.LANDevice{privateAliasTestLAN(privateAliasDevice, "jetson")}, cloudErr: errors.New("offline")}, wantID: privateAliasDevice},
		{name: "signed mesh binds friendly name", alias: friendly, sources: sightings{mesh: privateAliasTestMesh(t, privateAliasDevice, "jetson")}, wantID: privateAliasDevice},
		{name: "Cloud binds friendly name", alias: friendly, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "jetson")}}, wantID: privateAliasDevice},
		{name: "Cloud legacy name uses the app DNS label", alias: privatealias.Alias{Host: "jetson-a.wendy.internal", Label: "jetson-a"}, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "Jetson A")}}, wantID: privateAliasDevice},
		{name: "legacy Cloud name collides with exact mesh name", alias: privatealias.Alias{Host: "jetson-a.wendy.internal", Label: "jetson-a"}, sources: sightings{mesh: privateAliasTestMesh(t, privateAliasOtherDevice, "jetson-a"), cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "Jetson A")}}, wantError: "ambiguous"},
		{name: "all sources agree", alias: friendly, sources: sightings{mesh: privateAliasTestMesh(t, privateAliasDevice, "jetson"), lan: []models.LANDevice{privateAliasTestLAN(privateAliasDevice, "jetson")}, cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "jetson")}}, wantID: privateAliasDevice},
		{name: "LAN conflicts with signed mesh", alias: friendly, sources: sightings{mesh: privateAliasTestMesh(t, privateAliasDevice, "jetson"), lan: []models.LANDevice{privateAliasTestLAN(privateAliasOtherDevice, "jetson")}}, wantError: "ambiguous"},
		{name: "Cloud conflicts with saved name", alias: friendly, expected: expected, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasOtherDevice, "jetson")}}, wantError: "different device"},
		{name: "duplicate Cloud name", alias: friendly, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "jetson"), privateAliasTestCloud(privateAliasOtherDevice, "jetson")}}, wantError: "ambiguous"},
		{name: "repeated hyphens do not collapse", alias: privatealias.Alias{Host: "jetson--a.wendy.internal", Label: "jetson--a"}, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "jetson-a"), privateAliasTestCloud(privateAliasOtherDevice, "jetson--a")}}, wantID: privateAliasOtherDevice},
		{name: "reserved UUID cannot be claimed as friendly name", alias: uuidAlias, sources: sightings{cloud: []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasOtherDevice, "device-"+privateAliasDevice)}}, wantID: privateAliasDevice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := choose(tc.alias, tenant, tc.expected, tc.sources, time.Now())
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("candidate=%+v err=%v", got, err)
				}
				return
			}
			if err != nil || got.device.UUID().String() != tc.wantID {
				t.Fatalf("candidate=%+v err=%v", got, err)
			}
		})
	}
}

func TestPrivateDeviceAliasRejectsForeignOrMalformedHints(t *testing.T) {
	tenant, _ := meshid.ParseTenant(privateAliasTenant)
	alias, _, _ := privatealias.Parse("jetson.wendy.internal")
	foreignLAN := privateAliasTestLAN(privateAliasDevice, "jetson")
	foreignLAN.PrincipalURI = certs.DeviceSPIFFEURI(privateAliasOtherTenant, privateAliasDevice)
	foreignCloud := privateAliasTestCloud(privateAliasDevice, "jetson")
	foreignCloud.OrganizationId = privateAliasOtherTenant
	for _, mutate := range []func(*sightings){
		func(s *sightings) { s.mesh.Devices[0].Tenant = privateAliasOtherTenant },
		func(s *sightings) { s.mesh.Devices[0].Device = privateAliasOtherDevice },
		func(s *sightings) {
			s.mesh.Devices[0].Selector = "mesh://" + privateAliasOtherTenant + "/" + privateAliasDevice
		},
		func(s *sightings) {
			s.mesh.Devices[0].Expires = time.Now().Add(-90 * time.Second).UnixMilli()
		},
		func(s *sightings) { s.mesh.Captured = time.Now().Add(-11 * time.Second).UnixMilli() },
	} {
		sources := sightings{mesh: privateAliasTestMesh(t, privateAliasDevice, "jetson"), lan: []models.LANDevice{foreignLAN}, cloud: []*cloudpbv2.Asset{foreignCloud}}
		mutate(&sources)
		if got, err := choose(alias, tenant, nil, sources, time.Now()); err == nil {
			t.Fatalf("malformed/foreign discovery accepted %+v", got)
		}
	}
}

func TestPrivateDeviceAliasCloudPreparationFailureDoesNotListInventory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*config.AuthConfig) error
	}{
		{"renewal refused", func(*config.AuthConfig) error { return errors.New("renewal refused") }},
		{"organization changed", func(auth *config.AuthConfig) error {
			auth.Certificates[0].PrincipalURI = certs.DeviceSPIFFEURI(privateAliasOtherTenant, privateAliasDevice)
			return nil
		}},
		{"certificate removed", func(auth *config.AuthConfig) error { auth.Certificates = nil; return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Resolver{
				ReadMesh: func(context.Context) (sessionbroker.OperatorDirectory, error) {
					return sessionbroker.OperatorDirectory{}, nil
				},
				BrowseLAN: func(context.Context) ([]models.LANDevice, error) {
					return []models.LANDevice{privateAliasTestLAN(privateAliasDevice, "jetson")}, nil
				},
			}
			r.Prepare = func(_ context.Context, auth *config.AuthConfig) error { return tc.prepare(auth) }
			listed := false
			r.FetchCloud = func(context.Context, *config.AuthConfig, bool) ([]*cloudpbv2.Asset, error) {
				listed = true
				return nil, nil
			}
			auth := privateAliasTestAuth()
			alias, _, _ := privatealias.Parse("jetson.wendy.internal")
			tenant, _ := meshid.ParseTenant(privateAliasTenant)
			sources, _, err := r.gather(context.Background(), alias, tenant, nil, &auth)
			if err != nil {
				t.Fatal(err)
			}
			if listed || sources.cloudErr == nil || len(sources.lan) != 1 {
				t.Fatalf("unprepared inventory listed or independent LAN discovery lost: listed=%v sources=%+v", listed, sources)
			}
		})
	}
}

func TestPrivateDeviceAliasRejectsTruncatedFriendlyMeshDirectory(t *testing.T) {
	tenant, _ := meshid.ParseTenant(privateAliasTenant)
	friendly, _, _ := privatealias.Parse("jetson.wendy.internal")
	uuidAlias, _, _ := privatealias.Parse("device-" + privateAliasDevice + ".wendy.internal")
	snapshot := privateAliasTestMesh(t, privateAliasDevice, "jetson")
	snapshot.Truncated = true
	for _, tc := range []struct {
		name    string
		alias   privatealias.Alias
		cloud   []*cloudpbv2.Asset
		wantErr bool
	}{
		{"friendly mesh alone", friendly, nil, true},
		{"Cloud cannot exclude hidden mesh collision", friendly, []*cloudpbv2.Asset{privateAliasTestCloud(privateAliasDevice, "jetson")}, true},
		{"UUID remains usable", uuidAlias, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, err := choose(tc.alias, tenant, nil, sightings{mesh: snapshot, cloud: tc.cloud}, time.Now())
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "incomplete mesh directory") {
					t.Fatalf("incomplete collision authority accepted: %+v err=%v", candidate, err)
				}
			} else if err != nil || candidate.mesh != snapshot.Devices[0].Selector {
				t.Fatalf("explicit UUID route lost: %+v err=%v", candidate, err)
			}
		})
	}
}

func TestPrivateDeviceAliasNonInteractiveRouting(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, matched, err := Connect(ctx, "ordinary.local"); matched || err != nil {
		t.Fatalf("ordinary target intercepted: matched=%t err=%v", matched, err)
	}
	if _, matched, err := Connect(ctx, "jetson.wendy.internal"); !matched || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled private target escaped to DNS: matched=%t err=%v", matched, err)
	}
}

func TestPrivateDeviceAliasCloudLiteKeepsSeparateBinding(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "WENDY_CONFIG_DIR"} {
		t.Setenv(key, dir)
	}
	auth := privateAliasTestAuth()
	if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{auth}}); err != nil {
		t.Fatal(err)
	}
	deviceID, osType := privateAliasDevice, accountops.LiteOS
	asset := privateAliasTestCloud(privateAliasOtherDevice, "sensor")
	asset.PkiDeviceName, asset.OsType = &deviceID, &osType
	r := Resolver{
		ReadMesh: func(context.Context) (sessionbroker.OperatorDirectory, error) {
			return sessionbroker.OperatorDirectory{}, nil
		},
		BrowseLAN: func(context.Context) ([]models.LANDevice, error) { return nil, nil },
		Prepare:   func(context.Context, *config.AuthConfig) error { return nil },
		FetchCloud: func(context.Context, *config.AuthConfig, bool) ([]*cloudpbv2.Asset, error) {
			return []*cloudpbv2.Asset{asset}, nil
		},
	}
	const alias = "sensor.wendy.internal"
	got, matched, err := r.Connect(t.Context(), alias)
	if !matched || err != nil || got == nil || got.Agent != nil || got.Lite == nil {
		t.Fatalf("expected deferred Lite route: got=%+v matched=%t err=%v", got, matched, err)
	}
	defer got.Close()
	info := got.Lite.ConnectionInfo
	if info["deviceId"] != deviceID || info["assetId"] != asset.Id || !strings.Contains(got.Selector, asset.Id) {
		t.Fatalf("lost routing or enrolled identity: selector=%q info=%+v", got.Selector, info)
	}
	// A renewal constrained to a different enrolled device must never
	// acquire this route, even if the routing ID matches its old device ID.
	other := route{device: privateAliasTestDevice(t, asset.Id)}.identity()
	ctx := (cloudaccess.AppTunnelIdentity{Device: &other}).Context(t.Context())
	if got, matched, err := r.Connect(ctx, alias); got != nil || !matched || err == nil || !strings.Contains(err.Error(), "device identity changed") {
		t.Fatalf("unexpected renewal result: got=%+v matched=%t err=%v", got, matched, err)
	}
}
