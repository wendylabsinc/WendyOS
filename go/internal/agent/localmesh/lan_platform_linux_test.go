//go:build linux

package localmesh

import (
	"github.com/miekg/dns"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalLANPlatformAdvertisements(t *testing.T) {
	self, peer := lanDevice(t, 445), lanDevice(t, 460)
	selected := lanInterface{iface: net.Interface{Index: 3}, ip: net.IPv4(192, 168, 2, 3)}
	udp, err := lanMDNSService(&Credentials{Device: peer}, selected)
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := tlsLANMDNSService(&Credentials{Device: peer}, selected, "router")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		zone    lanMDNSZone
		service string
	}{
		{"UDP", udp, lanService}, {"TCP", tcp, tlsLANService},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := &dns.Msg{Answer: tc.zone.Records(dns.Question{Name: tc.service + ".local.", Qtype: dns.TypePTR, Qclass: dns.ClassINET})}
			wire, err := message.Pack()
			if err != nil {
				t.Fatal(err)
			}
			var received dns.Msg
			if err = received.Unpack(wire); err != nil {
				t.Fatal(err)
			}
			entries := entriesFromLANServiceResponse(&received, tc.service)
			if len(entries) != 1 {
				t.Fatal(entries)
			}
			platform := ""
			for _, field := range entries[0].InfoFields {
				key, value, ok := strings.Cut(field, "=")
				if ok && strings.EqualFold(key, "platform") {
					platform = value
				}
			}
			if platform != "WendyOS" {
				t.Fatalf("platform=%q", platform)
			}
			if tc.name == "UDP" {
				if device, _, ok := parseLANEntry(entries[0], self); !ok || device != peer {
					t.Fatal("native UDP advertisement unavailable")
				}
			} else {
				device, _, role, ok := parseTLSLANEntry(entries[0], self)
				if !ok || device != peer || shouldDialTLSLAN(entries[0], role) {
					t.Fatal("WendyOS TCP discovery planning differs")
				}
			}
		})
	}
}

func TestManagedWiFiObservationDistinguishesRemovalFromFailure(t *testing.T) {
	dir := t.TempDir()
	// Give the real command parser controlled iw responses, including failures.
	tool := `#!/bin/sh
case "$3" in
 info) printf '%s\n' "$IW_INFO"; exit "$IW_INFO_STATUS" ;;
 link) printf '%s\n' "$IW_LINK"; exit "$IW_LINK_STATUS" ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "iw"), []byte(tool), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name, info, link, infoStatus, linkStatus string
		eligible, unknown                        bool
	}{
		{"associated", "type managed", "Connected to 00:11:22:33:44:55", "0", "0", true, false},
		{"disconnected", "type managed", "Not connected.", "0", "0", false, false},
		{"access point", "type AP", "", "0", "0", false, false},
		{"info unavailable", "", "", "1", "0", false, true},
		{"link unavailable", "type managed", "", "0", "1", false, true},
		{"incomplete info", "", "", "0", "0", false, true},
		{"incomplete link", "type managed", "", "0", "0", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IW_INFO", tc.info)
			t.Setenv("IW_LINK", tc.link)
			t.Setenv("IW_INFO_STATUS", tc.infoStatus)
			t.Setenv("IW_LINK_STATUS", tc.linkStatus)
			ok, err := managedWiFiStatus(t.Context(), "wlan0")
			if ok != tc.eligible || (err != nil) != tc.unknown {
				t.Fatalf("eligible=%v, err=%v", ok, err)
			}
		})
	}
}

func TestWiFiLinkStatusSeparatesIdleFromOtherModes(t *testing.T) {
	dir := t.TempDir()
	tool := "#!/bin/sh\ncase \"$3\" in\n info) echo \"type $IW_TYPE\" ;;\n link) echo \"$IW_LINK\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "iw"), []byte(tool), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name, kind, link    string
		managed, associated bool
	}{
		{"associated", "managed", "Connected to 00:11:22:33:44:55", true, true},
		{"between access points", "managed", "Not connected.", true, false},
		{"access point", "AP", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IW_TYPE", tc.kind)
			t.Setenv("IW_LINK", tc.link)
			managed, associated, err := wifiLinkStatus(t.Context(), "wlan0")
			if err != nil || managed != tc.managed || associated != tc.associated {
				t.Fatalf("managed=%v associated=%v err=%v", managed, associated, err)
			}
		})
	}
}
