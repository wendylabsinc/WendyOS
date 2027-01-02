//go:build !ios && !android

package meshhost_test

import (
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/meshhost"
)

func TestExplicitHelperOrEmbedded(t *testing.T) {
	if err := meshhost.Configure(t.TempDir()); err == nil {
		t.Fatal("accepted a directory as explicit helper")
	}
	if err := meshhost.Configure(""); err != nil {
		t.Fatal(err)
	}
	if err := meshhost.SetActive(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if active, _ := sessionbroker.EmbeddedStatus(); active {
		t.Fatal("embedded broker still active")
	}
	if err := meshhost.SetActive(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if active, err := sessionbroker.EmbeddedStatus(); !active || err != nil {
		t.Fatalf("resume: %v %v", active, err)
	}
}

func TestVPNHandoff(t *testing.T) {
	if err := meshhost.Configure(""); err != nil {
		t.Fatal(err)
	}
	check := func(step string, transition error, wantActive bool) {
		t.Helper()
		if transition != nil {
			t.Fatalf("%s: %v", step, transition)
		}
		var wantErr error
		if !wantActive {
			wantErr = sessionbroker.ErrEmbeddedSuspended
		}
		if active, err := sessionbroker.EmbeddedStatus(); active != wantActive || !errors.Is(err, wantErr) {
			t.Fatalf("%s: status = (%v, %v), want (%v, %v)", step, active, err, wantActive, wantErr)
		}
	}
	ctx := t.Context()
	check("handoff", meshhost.SetVPNOwned(ctx, true), false)
	check("background", meshhost.SetActive(ctx, false), false)
	check("foreground while owned", meshhost.SetActive(ctx, true), false)
	check("foreground release", meshhost.SetVPNOwned(ctx, false), true)
	check("second handoff", meshhost.SetVPNOwned(ctx, true), false)
	check("background again", meshhost.SetActive(ctx, false), false)
	check("background release", meshhost.SetVPNOwned(ctx, false), false)
	check("foreground after release", meshhost.SetActive(ctx, true), true)
}
