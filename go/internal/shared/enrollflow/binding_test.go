package enrollflow

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestBindVerifiedRejectsAllNamesOnConflict(t *testing.T) {
	cfg := new(config.Config)
	id := certs.WendyIdentity{OrgID: 42, EntityType: certs.EntityAsset, EntityID: "a"}
	cfg.SetDevicePin("other", 42, "cloud", "b", "")
	if changed, err := BindVerified(cfg, "cloud", id, "new", "other"); err == nil || changed {
		t.Fatal("conflicting device accepted")
	}
	if _, ok := cfg.DevicePinFor("new"); ok {
		t.Fatal("partial binding was written")
	}
	if changed, err := BindVerified(cfg, "cloud", id, "new", "name"); err != nil || !changed {
		t.Fatalf("first binding: changed=%v err=%v", changed, err)
	}
	for _, name := range []string{"new", "name"} {
		pin, ok := cfg.DevicePinFor(name)
		if !ok || pin.AssetID != "a" {
			t.Fatal("missing verified binding", name)
		}
	}
	if changed, err := BindVerified(cfg, "cloud", id, "new", "name"); err != nil || changed {
		t.Fatalf("repeated binding: changed=%v err=%v", changed, err)
	}
}
