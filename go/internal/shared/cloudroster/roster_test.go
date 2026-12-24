package cloudroster

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func TestOnlineNeedsActiveIdentity(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	if targets, err := Online(context.Background()); targets != nil || !errors.Is(err, config.ErrNotLoggedIn) {
		t.Fatalf("expected an authentication error, got targets=%v error=%v", targets, err)
	}
	if _, err := List(context.Background(), &config.AuthConfig{}, true); err == nil {
		t.Fatal("attempted a roster lookup without a certificate")
	}
}

func TestTargetsKeepSelectorSeparateFromEnrolledName(t *testing.T) {
	const tenant = "00000000-0000-4000-8000-000000000001"
	const id = "00000000-0000-4000-8000-000000000002"
	const binding = "00000000-0000-4000-8000-000000000003"
	auth := &config.AuthConfig{CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/test"}}}
	asset := &v2.Asset{Id: id, OrganizationId: tenant, PkiDeviceName: new(binding), Name: "board", OsType: new("wendy-lite"), IpAddress: new("192.0.2.1")}
	targets, err := (Roster{V2: []*v2.Asset{asset}}).targets(auth)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v error=%v", targets, err)
	}
	target := targets[0]
	want := "cloud://cloud.example:443/tenant/" + tenant + "/asset/" + id
	if target.ID != want || target.Selector != want || !target.Lite || target.Transport != "Cloud" || target.Name != "board" || target.Address != "192.0.2.1" {
		t.Fatalf("wrong target: %+v", target)
	}
	if got := Identity(auth, id, asset).EntityID; got != binding {
		t.Fatalf("expected enrolled device %q, got %q", binding, got)
	}
	if _, err := LegacyAssets(context.Background(), auth, true); err == nil {
		t.Fatal("legacy listing accepted a tenant session")
	}
	bad := Roster{V2: []*v2.Asset{asset, {Id: "not-an-id"}}}
	if partial, err := bad.targets(auth); err == nil || partial != nil {
		t.Fatalf("did not reject partial targets: %v %v", partial, err)
	}
}

func TestLegacyTargets(t *testing.T) {
	auth := &config.AuthConfig{CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	targets, err := (Roster{Legacy: []*cloudpb.Asset{{Id: 42, Name: "box"}}}).targets(auth)
	if err != nil || len(targets) != 1 {
		t.Fatalf("targets=%v error=%v", targets, err)
	}
	target := targets[0]
	want := "cloud://cloud.example:443/org/7/asset/42"
	if target.ID != want || target.Selector != want || target.Lite || target.Transport != "Cloud" || target.Name != "box" {
		t.Fatalf("wrong target: %+v", target)
	}
}

func TestSeedPinsFromCloudAssets(t *testing.T) {
	auth := &config.AuthConfig{CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	for _, tc := range []struct {
		name   string
		before map[string]config.DevicePin
		assets []*cloudpb.Asset
		want   map[string]string
	}{
		{"cloud pin per asset", nil, []*cloudpb.Asset{{Id: 42, Name: "box"}}, map[string]string{"box": "42"}},
		{"replace conflicting LAN pin", map[string]config.DevicePin{"box": {OrgID: 7, AssetID: "99", CloudGRPC: auth.CloudGRPC, Source: config.PinSourceLAN}},
			[]*cloudpb.Asset{{Id: 42, Name: "Box.local."}}, map[string]string{"box": "42"}},
		{"ignore unnamed assets", nil, []*cloudpb.Asset{{Id: 1}, {Id: 2}}, nil},
		{"ignore unusable IDs", nil, []*cloudpb.Asset{{Name: "box"}, {Name: "camera", Id: -1}}, nil},
		{"update drifted asset", map[string]config.DevicePin{
			"box":   {OrgID: 7, CloudGRPC: auth.CloudGRPC, AssetID: "42", Source: config.PinSourceCloud},
			"other": {OrgID: 7, CloudGRPC: auth.CloudGRPC, AssetID: "99", Source: config.PinSourceCloud}},
			[]*cloudpb.Asset{{Name: "box", Id: 42}, {Name: "other", Id: 43}}, map[string]string{"box": "42", "other": "43"}},
		{"mixed roster", nil, []*cloudpb.Asset{{Name: "box"}, {Id: 7}, {Name: "other", Id: 42}}, map[string]string{"other": "42"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WENDY_CONFIG_DIR", dir)
			if tc.before != nil {
				if err := config.Save(&config.Config{DevicePins: tc.before}); err != nil {
					t.Fatal(err)
				}
			}
			r := Roster{Legacy: tc.assets}
			if err := r.SeedPins(auth); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.DevicePins) != len(tc.want) {
				t.Fatalf("pins=%v want=%v", cfg.DevicePins, tc.want)
			}
			for name, id := range tc.want {
				pin, ok := cfg.DevicePinFor(name)
				want := config.DevicePin{OrgID: 7, CloudGRPC: auth.CloudGRPC, AssetID: id, Source: config.PinSourceCloud}
				if !ok || pin != want {
					t.Fatalf("pin for %q=%+v, want %+v", name, pin, want)
				}
			}
			// A repeated or entirely unusable roster must not attempt a write.
			release, err := flock.Acquire(filepath.Join(dir, "config.lock"), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if err := r.SeedPins(auth); err != nil {
				t.Fatalf("unchanged roster waited on config lock: %v", err)
			}
		})
	}
}

// A roster refresh and a LAN pin update can race in different hosts.
// Exercise both under the same config lock with isolated fixture data.
func TestLegacySeedPinsKeepsConcurrentProfileEdits(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	auth := &config.AuthConfig{CloudGRPC: "cloud.example:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}}
	roster := Roster{Legacy: []*cloudpb.Asset{{Name: "from-roster", Id: 42}}}
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		errs <- roster.SeedPins(auth)
	}()
	go func() {
		<-start
		errs <- config.Update(func(cfg *config.Config) (bool, error) {
			cfg.SetDevicePin("observed", 7, auth.CloudGRPC, "88", "")
			return true, nil
		})
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"from-roster": "42", "observed": "88"} {
		if got, ok := cfg.DevicePinFor(name); !ok || got.AssetID != id {
			t.Errorf("lost %q update: %+v", name, got)
		}
	}
}
