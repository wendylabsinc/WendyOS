package commands

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestNetDevicePicker(t *testing.T) {
	restoreDeviceGlobals(t)
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_ANALYTICS", "false")
	t.Setenv("WENDY_NO_UPDATE_CHECK", "1")
	t.Setenv("WENDY_AGENT_SOCKET", "")
	t.Setenv(deviceEnvVar, "")
	oldPicker, oldTTY := pickTargetDeviceFn, isInteractiveTerminalFn
	t.Cleanup(func() { pickTargetDeviceFn, isInteractiveTerminalFn = oldPicker, oldTTY })

	// connect, disconnect and services use this computer's router.
	for _, tc := range []struct {
		args    []string
		jsonErr error
	}{
		{[]string{"status"}, errNoDevice},
		{[]string{"topology"}, errNoDevice},
		{[]string{"configure"}, errNoLocalMeshSettings},
		{[]string{"configure", "--ble=false"}, errNoDevice},
		{[]string{"forward", "8080:80"}, errNoDevice},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			picks := 0
			pickTargetDeviceFn = func(context.Context, map[string]bool, bool, bool, bool) (*SelectedDevice, error) {
				picks++
				return nil, ErrUserCancelled
			}
			check := func(wantErr error, wantPicks int, flags ...string) {
				t.Helper()
				picks = 0
				root := NewRootCmd()
				root.SetArgs(slices.Concat([]string{"net"}, tc.args, flags))
				err := root.ExecuteContext(t.Context())
				if !errors.Is(err, wantErr) || picks != wantPicks {
					t.Fatalf("picker calls=%d, error=%v, want %d and %v", picks, err, wantPicks, wantErr)
				}
			}
			isInteractiveTerminalFn = func() bool { return true }
			check(ErrUserCancelled, 1)
			check(tc.jsonErr, 0, "--json")

			isInteractiveTerminalFn = func() bool { return false }
			check(tc.jsonErr, 0)

			// Invalid selectors fail before discovery and must never reopen the picker.
			isInteractiveTerminalFn = func() bool { return true }
			check(errInvalidDeviceName, 0, "--device", "123")
			t.Setenv(deviceEnvVar, "123")
			check(errInvalidDeviceName, 0)
		})
	}
}

func TestLocalMeshFlagsPreservePresenceAndIndependentCarriers(t *testing.T) {
	root := newNetCmd()
	cmd, _, err := root.Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := localMeshRequest(cmd); err == nil {
		t.Fatal("accepted empty partial update")
	}
	if err := cmd.ParseFlags([]string{"--participate=true", "--share-uplink=false", "--nan=false", "--ble=true", "--ethernet=false", "--infrastructure-wifi=true"}); err != nil {
		t.Fatal(err)
	}
	req, err := localMeshRequest(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if req.Participate == nil || !*req.Participate || req.ShareUplink == nil || *req.ShareUplink ||
		req.Nan == nil || *req.Nan || req.Ble == nil || !*req.Ble || req.Ethernet == nil || *req.Ethernet ||
		req.InfrastructureWifi == nil || !*req.InfrastructureWifi || req.Roam != nil {
		t.Fatalf("partial settings lost or carriers coupled: %+v", req)
	}
	if cmd.CommandPath() != "net configure" {
		t.Fatalf("command path = %q", cmd.CommandPath())
	}
}

func TestNetCommandRegistration(t *testing.T) {
	root := NewRootCmd()
	net, _, err := root.Find([]string{"net"})
	if err != nil || net.Name() != "net" || net.Hidden || net.GroupID != "manage" {
		t.Fatalf("net command is not visible in Manage: %v, %v", net, err)
	}
	for _, name := range []string{"configure", "status", "topology"} {
		cmd, remaining, err := root.Find([]string{"net", name})
		if err != nil || len(remaining) != 0 || cmd.CommandPath() != "wendy net "+name || cmd.RunE == nil {
			t.Fatalf("net %s failed to resolve: %v, %v, %v", name, cmd, remaining, err)
		}
		for _, flag := range []string{"device", "json"} {
			if cmd.InheritedFlags().Lookup(flag) == nil {
				t.Fatalf("net %s lost --%s", name, flag)
			}
		}
		for _, alias := range []string{"wendy-net", "local-mesh", "nan-mesh"} {
			legacy, remaining, err := root.Find([]string{"device", alias, name})
			if err != nil || len(remaining) != 0 || legacy.Name() != name || !legacy.Parent().Hidden {
				t.Fatalf("hidden compatibility path device %s %s failed: %v, %v", alias, name, legacy, err)
			}
		}
	}
}

func TestLocalMeshNANBandFlagsPreserveOmittedFields(t *testing.T) {
	cmd, _, err := newNetCmd().Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags([]string{"--nan-2ghz=false", "--nan-5ghz-channel=48", "--nan-5ghz-slots=20"}); err != nil {
		t.Fatal(err)
	}
	req, err := localMeshRequest(cmd)
	if err != nil {
		t.Fatal(err)
	}
	low, high := req.GetNanLowBand(), req.GetNanHighBand()
	if low == nil || low.Enabled == nil || low.GetEnabled() || low.Channel != nil || low.Slots != nil {
		t.Fatalf("unexpected 2.4 GHz update: %v", low)
	}
	if high == nil || high.Enabled != nil || high.GetChannel() != 48 || high.GetSlots() != 20 || req.Nan != nil {
		t.Fatalf("unexpected 5 GHz update: %v", high)
	}
}
