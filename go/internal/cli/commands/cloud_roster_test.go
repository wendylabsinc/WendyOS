package commands

import (
	"context"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudroster"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestCloudRosterOnlineMatchesTerminalAcrossPages(t *testing.T) {
	auth := discoveryV2Auth(t, 205, false)
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	targets, err := cloudroster.Online(ctx)
	if err != nil {
		t.Fatal(err)
	}
	devices, err := listCloudDiscoveryDevices(ctx, auth, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 205 || len(devices) != len(targets) {
		t.Fatalf("targets=%d devices=%d", len(targets), len(devices))
	}
	for i, target := range targets {
		selector, err := cloudDiscoverySelector(auth, devices[i])
		if err != nil || target.Selector != selector || target.Name != "online-device" {
			t.Fatalf("device %d: selector=%q target=%+v error=%v", i, selector, target, err)
		}
	}
}

func TestCloudRosterExplanatoryLookupLeavesPinsUntouched(t *testing.T) {
	auth := discoveryV2Auth(t, 1, false)
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := listCloudDiscoveryDevices(ctx, auth, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.DevicePins) != 0 {
		t.Fatal("explanatory lookup changed pins")
	}
	if _, err := cloudroster.Online(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if pin, ok := cfg.DevicePinFor("online-device"); !ok || pin.Source != config.PinSourceCloud {
		t.Fatalf("discovery did not seed pin: %+v", pin)
	}
}
