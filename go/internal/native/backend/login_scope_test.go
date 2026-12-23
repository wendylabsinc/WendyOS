package backend

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/savedaccount"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func (b *Backend) login(development bool, start func(context.Context, bool, func(string)) error) error {
	return b.loginWithSelection(development, func(ctx context.Context, development bool, open func(string)) (browserlogin.Selection, error) {
		return browserlogin.Selection{}, start(ctx, development, open)
	})
}

func TestLoginDoneCarriesSavedSelection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newTestBackend()
		want := browserlogin.Selection{Context: "new", Organization: "tenant"}
		if err := b.loginWithSelection(false, func(context.Context, bool, func(string)) (browserlogin.Selection, error) { return want, nil }); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got := b.Poll()
		var saved browserlogin.Selection
		if len(got) != 1 || got[0].Kind != EventLoginDone || json.Unmarshal([]byte(got[0].Text), &saved) != nil || saved != want {
			t.Fatalf("unexpected completion %+v", got)
		}
	})
}

func TestMobileSecondSignInDiscardsLateInventory(t *testing.T) {
	if isolateEmbeddedHost(t) {
		return
	}
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	const tenant = "22222222-2222-2222-2222-222222222222"
	if err := config.Save(&config.Config{CurrentContext: "old", Auth: []config.AuthConfig{
		{Name: "old", CloudGRPC: "old.example.invalid:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/11111111-1111-1111-1111-111111111111/operator/user"}}},
		{Name: "new", CloudGRPC: "new.example.invalid:443", Certificates: []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + tenant + "/operator/user"}}},
	}}); err != nil {
		t.Fatal(err)
	}
	b := newTestBackend()
	transition := func(active bool, account, org string) {
		t.Helper()
		if err := b.SetMobileState(active, account, org); err != nil {
			t.Fatal(err)
		}
		if running, _ := sessionbroker.EmbeddedStatus(); running != active {
			t.Fatalf("broker active %v for %q, want %v", running, account, active)
		}
	}
	transition(true, "old", "")
	started, release := make(chan struct{}), make(chan struct{})
	b.discoverNearby = func(context.Context) ([]discovery.Target, error) {
		current, err := savedaccount.Current()
		if current.Context == "old" {
			close(started)
			<-release
		}
		return []discovery.Target{{Name: current.Context}}, err
	}
	late := make(chan error, 1)
	go func() {
		devices, err := b.Nearby()
		if len(devices) != 0 {
			err = errors.New("returned stale devices")
		}
		late <- err
	}()
	select {
	case <-started:
	case err := <-late:
		t.Fatalf("scan ended early: %v", err)
	}
	transition(false, "new", tenant)
	if current, err := savedaccount.Current(); err != nil || current.Context != "new" {
		t.Fatalf("paused default %+v %v", current, err)
	}
	close(release)
	if err := <-late; !errors.Is(err, context.Canceled) {
		t.Fatalf("old scan %v", err)
	}
	transition(true, "new", tenant)
	devices, err := b.Nearby()
	if err != nil || len(devices) != 1 || devices[0].Name != "new" || b.mobileScope != "new\x00"+tenant {
		t.Fatalf("scope %q devices %v err %v", b.mobileScope, devices, err)
	}
}
