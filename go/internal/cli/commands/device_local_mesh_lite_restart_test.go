package commands

import (
	"bytes"
	jsonpkg "encoding/json"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

func TestLiteNetStatusWarnsBeforeCarrierRestart(t *testing.T) {
	previous := jsonOutput
	defer func() { jsonOutput = previous }()
	for _, json := range []bool{false, true} {
		jsonOutput = json
		var output, warnings bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&output)
		cmd.SetErr(&warnings)
		if err := printLiteNetStatus(cmd, &litepb.WendyComNetStatus{Restarting: true}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(warnings.String(), "settings applied; the device is restarting") {
			t.Fatalf("missing restart warning: %q", warnings.String())
		}
		if json {
			var decoded map[string]any
			if err := jsonpkg.Unmarshal(output.Bytes(), &decoded); err != nil || decoded["restarting"] != true {
				t.Fatalf("missing machine-readable status: %q (%v)", output.String(), err)
			}
		}
	}
}

func TestLiteNetPartialUpdatePreservesOmittedSettings(t *testing.T) {
	root := newDeviceLocalMeshCmd()
	cmd, _, err := root.Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags([]string{"--participate=false", "--ble=true", "--ble-max-links=2", "--ble-outgoing-links=0"}); err != nil {
		t.Fatal(err)
	}
	config := &litepb.WendyComNetConfig{Enabled: true, InfrastructureWifi: true, Nan: true, BleLimits: &litepb.WendyComNetLinkLimits{}, WifiLinks: 3, NanLinks: 4}
	if err := meshUpdate(cmd).ApplyLite(config); err != nil {
		t.Fatal(err)
	}
	if config.Enabled || !config.Ble || !config.InfrastructureWifi || !config.Nan || config.BleLimits.GetMax() != 2 || config.BleLimits.Outgoing == nil || config.BleLimits.GetOutgoing() != 0 || config.WifiLinks != 3 || config.NanLinks != 4 {
		t.Fatalf("partial update lost explicit false/zero or omitted settings: %v", config)
	}
}

func TestLiteNetStatusRejectsMissingResponse(t *testing.T) {
	if err := printLiteNetStatus(&cobra.Command{}, nil); err == nil {
		t.Fatal("missing status was reported as a disabled net")
	}
}

func TestLiteEthernetAndWiFiAwareUseAdvertisedSettings(t *testing.T) {
	cmd, _, err := newDeviceLocalMeshCmd().Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags([]string{"--ethernet=false", "--ethernet-outgoing-links=0", "--nan-max-links=4"}); err != nil {
		t.Fatal(err)
	}
	config := &litepb.WendyComNetConfig{}
	if err := meshUpdate(cmd).ApplyLite(config); err == nil {
		t.Fatal("accepted Ethernet on firmware without the carrier")
	}
	config.Ethernet = proto.Bool(true)
	config.NanLimits = &litepb.WendyComNetLinkLimits{Outgoing: proto.Uint32(1), Max: proto.Uint32(2)}
	if err := meshUpdate(cmd).ApplyLite(config); err == nil {
		t.Fatal("accepted numeric Ethernet settings without an advertised pair")
	}
	config.EthernetLimits = &litepb.WendyComNetLinkLimits{Outgoing: proto.Uint32(2), Max: proto.Uint32(3)}
	if err := meshUpdate(cmd).ApplyLite(config); err != nil {
		t.Fatal(err)
	}
	if config.GetEthernet() || config.EthernetLimits.GetOutgoing() != 0 || config.EthernetLimits.GetMax() != 3 ||
		config.NanLimits.GetOutgoing() != 1 || config.NanLimits.GetMax() != 4 {
		t.Fatalf("wrong per-carrier settings: %v", config)
	}
	var output bytes.Buffer
	cmd.SetOut(&output)
	if err := printLiteNetStatus(cmd, &litepb.WendyComNetStatus{Desired: config}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Ethernet mesh links: 0 outgoing / 3 max", "NAN mesh links: 1 outgoing / 4 max", "Device mesh slot capacity:"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("missing %q in %s", want, output.String())
		}
	}
}

func TestLocalNetConfigureRejectsEmptyUpdateBeforeResolvingDevice(t *testing.T) {
	root := newDeviceLocalMeshCmd()
	cmd, _, err := root.Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, nil); err == nil || !strings.Contains(err.Error(), "specify a Wendy Net setting") {
		t.Fatalf("empty update = %v", err)
	}
}

func TestMeshLimitFlagsUseSamePolicyOnAgentAndLite(t *testing.T) {
	cmd, _, err := newDeviceLocalMeshCmd().Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range legacyLiteLimitFlags {
		f := cmd.Flags().Lookup(flag.name)
		if f == nil || !f.Hidden || f.Deprecated == "" {
			t.Fatalf("legacy flag %s must be hidden and deprecated", flag.name)
		}
	}
	if err := cmd.ParseFlags([]string{"--wifi-outgoing-links=2", "--wifi-max-links=3"}); err != nil {
		t.Fatal(err)
	}
	request, err := meshUpdate(cmd).AgentRequest()
	if err != nil {
		t.Fatal(err)
	}
	agent := request.GetLimits().GetWifi()
	if agent.GetOutgoing() != 2 || agent.GetMax() != 3 || request.GetLimits().GetEthernet() != nil {
		t.Fatalf("incorrect agent update %v", request)
	}
	if err := meshUpdate(cmd).ApplyLite(&litepb.WendyComNetConfig{}); err == nil {
		t.Fatal("older firmware accepted unsupported numeric flag")
	}
	config := &litepb.WendyComNetConfig{WifiLimits: &litepb.WendyComNetLinkLimits{}}
	if err := meshUpdate(cmd).ApplyLite(config); err != nil {
		t.Fatal(err)
	}
	if config.WifiLimits.GetOutgoing() != agent.GetOutgoing() || config.WifiLimits.GetMax() != agent.GetMax() {
		t.Fatalf("different Wi-Fi policy on Lite %v and agent %v", config.WifiLimits, agent)
	}
}

func TestLegacyLiteLinkFlagsWriteOriginalWireFields(t *testing.T) {
	cmd, _, err := newDeviceLocalMeshCmd().Find([]string{"configure"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags([]string{"--max-links=5", "--ble-links=0", "--wifi-links=3", "--nan-links=1", "--espnow-links=2"}); err != nil {
		t.Fatal(err)
	}
	config := &litepb.WendyComNetConfig{Enabled: true, BleLinks: 3}
	if err := meshUpdate(cmd).ApplyLite(config); err != nil {
		t.Fatal(err)
	}
	want := &litepb.WendyComNetConfig{Enabled: true, MaxLinks: 5, WifiLinks: 3, NanLinks: 1, EspnowLinks: proto.Uint32(2)}
	if !proto.Equal(config, want) {
		t.Fatalf("got %v, want %v", config, want)
	}
	if err := cmd.ParseFlags([]string{"--wifi-max-links=2"}); err != nil {
		t.Fatal(err)
	}
	if err := meshFlagError(meshUpdate(cmd).ApplyLite(config)); err == nil || !strings.Contains(err.Error(), "--wifi-links") {
		t.Fatalf("conflicting Wi-Fi limits: %v", err)
	}
}
