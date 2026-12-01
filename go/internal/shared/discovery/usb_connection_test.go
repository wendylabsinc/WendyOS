package discovery

import (
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// TestSetLANNetworkInterface is the pure logic every platform's newLANAnnotator
// override (darwin's init() in discovery_darwin.go, linux's in
// annotate_linux.go, windows' in annotate_windows.go) ultimately funnels
// through: it must set NetworkInterface, and derive the USB summary from the
// interface/display name and link speed only when the interface actually
// looks USB-backed and only when USB has not already been set upstream.
func TestSetLANNetworkInterface(t *testing.T) {
	nameRulesOnly(t)
	t.Run("USB-looking interface gets a USB summary with link speed", func(t *testing.T) {
		dev := &models.LANDevice{}
		setLANNetworkInterface(dev, "usb0", "", "480 Mbps")
		if dev.NetworkInterface != "usb0" {
			t.Errorf("NetworkInterface = %q, want %q", dev.NetworkInterface, "usb0")
		}
		if want := "usb0 480 Mbps"; dev.USB != want {
			t.Errorf("USB = %q, want %q", dev.USB, want)
		}
	})

	t.Run("display name distinct from interface name is parenthesized", func(t *testing.T) {
		dev := &models.LANDevice{}
		setLANNetworkInterface(dev, "Ethernet 3", "Remote NDIS Compatible Device", "425 Mbps")
		if want := "Remote NDIS Compatible Device (Ethernet 3) 425 Mbps"; dev.USB != want {
			t.Errorf("USB = %q, want %q", dev.USB, want)
		}
	})

	t.Run("no link speed omits the trailing speed", func(t *testing.T) {
		dev := &models.LANDevice{}
		setLANNetworkInterface(dev, "usb0", "", "")
		if want := "usb0"; dev.USB != want {
			t.Errorf("USB = %q, want %q", dev.USB, want)
		}
	})

	t.Run("non-USB interface leaves USB empty but still sets NetworkInterface", func(t *testing.T) {
		dev := &models.LANDevice{}
		setLANNetworkInterface(dev, "eth0", "", "1 Gbps")
		if dev.NetworkInterface != "eth0" {
			t.Errorf("NetworkInterface = %q, want %q", dev.NetworkInterface, "eth0")
		}
		if dev.USB != "" {
			t.Errorf("USB = %q, want empty for a non-USB-looking interface", dev.USB)
		}
	})

	t.Run("empty interface name is a no-op", func(t *testing.T) {
		dev := &models.LANDevice{NetworkInterface: "stale", USB: "stale-usb"}
		setLANNetworkInterface(dev, "", "irrelevant", "irrelevant")
		if dev.NetworkInterface != "stale" || dev.USB != "stale-usb" {
			t.Errorf("dev = %+v, want untouched", dev)
		}
	})

	t.Run("an already-set USB is not overwritten", func(t *testing.T) {
		dev := &models.LANDevice{USB: "already set upstream"}
		setLANNetworkInterface(dev, "usb0", "", "480 Mbps")
		if dev.USB != "already set upstream" {
			t.Errorf("USB = %q, want the pre-existing value preserved", dev.USB)
		}
		if dev.NetworkInterface != "usb0" {
			t.Errorf("NetworkInterface = %q, want %q", dev.NetworkInterface, "usb0")
		}
	})
}

// TestSanitiseDisplayName pins what survives of a name or version string taken
// from the network: text is kept, while escape sequences, C0/C1 controls and
// format characters are dropped and the length is capped.
func TestSanitiseDisplayName(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain ASCII", "Brave Dolphin", "Brave Dolphin"},
		{"version", "2026.06.30-133859-dev", "2026.06.30-133859-dev"},
		{"non-ASCII text", "Café Küche 📶", "Café Küche 📶"},
		{"ANSI sequences", "\x1b[2J\x1b[31mred\x1b[0m", "red"},
		{"bare ESC and other C0", "a\x1bb\tc\nd\x7f", "abcd"},
		{"C1 CSI", "a\u009b31mb", "a31mb"},
		{"bidi override", "abc\u202edef", "abcdef"},
		{"zero-width characters", "a\u200bb\ufeffc", "abc"},
		{"overlong", strings.Repeat("é", 300), strings.Repeat("é", maxDisplayNameLen)},
		{"surrounding space", "  orin  ", "orin"},
	}
	for _, c := range cases {
		if got := SanitiseDisplayName(c.in); got != c.want {
			t.Errorf("%s: SanitiseDisplayName(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// TestIsPlainLabel covers the names agents publish, which must all be kept:
// the title-cased form of every name validDeviceName and validHostname accept,
// and a desktop or macOS host name.
func TestIsPlainLabel(t *testing.T) {
	for _, s := range []string{
		"Brave Dolphin", "Orin Nano Pr319", "A", "Kitchen Pi 2", "Unknown Device",
		"A  B", // "a--b" title-cased
		strings.Repeat("a", 63),
		"Studio-MacBook-Pro.local", "3d-printer", "0.17.0", "2026.06.30-133859-dev",
	} {
		if !IsPlainLabel(s) {
			t.Errorf("IsPlainLabel(%q) = false, want true", s)
		}
	}
	for _, s := range []string{
		"", " led by a space", "-led-by-a-hyphen", strings.Repeat("a", maxDisplayNameLen+1),
		"semi;colon", "new\nline", "Café", "a\u202eb", "a\x1b[0mb", "quote\"d", "a/b", "a:b",
	} {
		if IsPlainLabel(s) {
			t.Errorf("IsPlainLabel(%q) = true, want false", s)
		}
	}
}

// nameRulesOnly tests the name rules macOS and Windows use on any host; Linux
// otherwise classifies by USB identity.
func nameRulesOnly(t *testing.T) {
	t.Helper()
	orig := usbGadgetIdentityFn
	usbGadgetIdentityFn = nil
	t.Cleanup(func() { usbGadgetIdentityFn = orig })
}

func TestLooksLikeUSBConnectionNCM(t *testing.T) {
	nameRulesOnly(t)
	if !looksLikeUSBConnection("ncm0", "") {
		t.Fatal("ncm0 should be classified as a USB connection")
	}
}
