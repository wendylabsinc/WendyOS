//go:build linux

package commands

import (
	"context"
	"net"
	"strings"
	"testing"
)

func TestResolveUSBSetupInterface_Override(t *testing.T) {
	orig := isWendyUSBGadget
	t.Cleanup(func() { isWendyUSBGadget = orig })
	isWendyUSBGadget = func(name string) bool { return name == "usb7" }

	got, err := resolveUSBSetupInterface("usb7")
	if err != nil || got != "usb7" {
		t.Fatalf("resolveUSBSetupInterface(override) = %q, %v; want usb7, nil", got, err)
	}
	// An ordinary USB network adapter is refused, never configured.
	if got, err := resolveUSBSetupInterface("enp195s0f3u1"); err == nil {
		t.Fatalf("resolveUSBSetupInterface(non-Wendy) = %q, nil; want an error", got)
	}
}

func TestResolveUSBSetupInterface_AutoDetect(t *testing.T) {
	orig := usbGadgetIfaceNames
	t.Cleanup(func() { usbGadgetIfaceNames = orig })
	for _, c := range []struct {
		names   []string
		want    string
		wantErr bool
	}{
		{nil, "", true},
		{[]string{"enp0s20f0u2"}, "enp0s20f0u2", false},
		{[]string{"enp0s20f0u2", "enp0s20f0u3"}, "", true},
	} {
		usbGadgetIfaceNames = func() ([]string, error) { return c.names, nil }
		got, err := resolveUSBSetupInterface("")
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("resolveUSBSetupInterface(%v) = %q, %v; want %q, error %v", c.names, got, err, c.want, c.wantErr)
		}
	}
}

// Without a terminal (an agent, a script, --json) nobody can answer the setup
// prompt, so discovery must say why the tethered device is missing instead of
// staying silent, on stderr so JSON on stdout stays intact.
func TestMaybeOfferUSBSetup_WithoutPromptPrintsNotice(t *testing.T) {
	orig := pendingUSBSetupIface
	origJSON, origInteractive := jsonOutput, isInteractiveTerminalFn
	t.Cleanup(func() {
		pendingUSBSetupIface = orig
		jsonOutput, isInteractiveTerminalFn = origJSON, origInteractive
	})
	cases := []struct {
		name        string
		json        bool
		interactive bool
	}{
		{"--json in a terminal", true, true},
		{"no terminal", false, false},
	}
	for _, c := range cases {
		jsonOutput = c.json
		interactive := c.interactive
		isInteractiveTerminalFn = func() bool { return interactive }

		pendingUSBSetupIface = func() string { return "enxaa" }
		got := captureStderr(t, func() { _ = maybeOfferUSBSetup(context.Background()) })
		if !strings.Contains(got, "enxaa") || !strings.Contains(got, "wendy discover") {
			t.Errorf("%s: stderr = %q, want the USB setup notice for enxaa", c.name, got)
		}

		pendingUSBSetupIface = func() string { return "" }
		if got := captureStderr(t, func() { _ = maybeOfferUSBSetup(context.Background()) }); got != "" {
			t.Errorf("%s, no gadget: stderr = %q, want nothing", c.name, got)
		}
	}
}

// The profile must follow the gadget across USB ports (MAC, never ifname) and
// be link-local: a stock device runs no DHCP server, so a DHCP or shared host
// profile never gets a working link.
func TestUSBSetupAddArgs(t *testing.T) {
	mac, err := net.ParseMAC("02:ab:cd:00:11:22")
	if err != nil {
		t.Fatal(err)
	}
	conn := usbSetupConnName(mac)
	if want := "wendy-usb-02abcd001122"; conn != want {
		t.Fatalf("usbSetupConnName(%s) = %q, want %q", mac, conn, want)
	}
	args := usbSetupAddArgs(conn, mac)
	kv := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		kv[args[i]] = args[i+1]
	}
	if _, ok := kv["ifname"]; ok {
		t.Errorf("args bind an interface name: %q", args)
	}
	for k, want := range map[string]string{
		"con-name":             conn,
		"ethernet.mac-address": "02:ab:cd:00:11:22",
		"ipv4.method":          "link-local",
		"ipv6.method":          "link-local",
	} {
		if kv[k] != want {
			t.Errorf("%s = %q, want %q (args %q)", k, kv[k], want, args)
		}
	}
}
