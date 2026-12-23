package commands

import (
	"testing"
)

func TestLocalMeshFlagsPreservePresenceAndIndependentCarriers(t *testing.T) {
	root := newNetCmd()
	cmd, _, err := root.Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := meshUpdate(cmd).AgentRequest(); err == nil {
		t.Fatal("accepted empty partial update")
	}
	if err := cmd.ParseFlags([]string{"--participate=true", "--share-uplink=false", "--nan=false", "--ble=true", "--ethernet=false", "--infrastructure-wifi=true"}); err != nil {
		t.Fatal(err)
	}
	req, err := meshUpdate(cmd).AgentRequest()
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
	req, err := meshUpdate(cmd).AgentRequest()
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
