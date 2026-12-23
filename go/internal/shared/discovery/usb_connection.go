package discovery

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"unicode"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// USBNetworkInterfaceNames returns the names of non-loopback network interfaces
// that are Wendy USB gadget links, classified as device discovery does (on
// Linux by the USB device's identity, see IsWendyUSBGadget). The CLI's USB-C
// auto-setup flow uses it to locate the host's gadget interface.
func USBNetworkInterfaceNames() ([]string, error) {
	ifaces, err := netInterfacesFn()
	if err != nil {
		return nil, fmt.Errorf("listing interfaces: %w", err)
	}
	var out []string
	for i := range ifaces {
		if ifaces[i].Flags&net.FlagLoopback != 0 {
			continue
		}
		if looksLikeUSBConnection(ifaces[i].Name, "") {
			out = append(out, ifaces[i].Name)
		}
	}
	return out, nil
}

// ansiEscapeRE matches ANSI/VT100 escape sequences (e.g. colour codes).
var ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// maxDisplayNameLen is the longest device name or version string kept from the
// network. A WendyOS device name is at most 63 characters.
const maxDisplayNameLen = 64

// SanitiseDisplayName sanitises a device name or version string sourced from
// the network (mDNS, TXT records, an agent probe) before it is rendered in the
// terminal or returned to an MCP client.
func SanitiseDisplayName(s string) string { return sanitiseNetworkString(s, maxDisplayNameLen) }

// IsPlainLabel reports whether s has the shape of the names and versions Wendy
// agents publish: WendyOS title-cases a device name it validated as a lowercase
// DNS label ("brave-dolphin" becomes "Brave Dolphin"), and the desktop and
// macOS agents publish the host name. That is ASCII letters, digits, spaces,
// hyphens and dots, led by a letter or digit, at most maxDisplayNameLen long.
func IsPlainLabel(s string) bool {
	if s == "" || len(s) > maxDisplayNameLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == ' ' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// sanitiseNetworkString strips ANSI escape sequences, C0/C1/DEL control
// characters and Unicode format characters (category Cf: bidirectional
// overrides, zero-width characters) from a string sourced from the network,
// then truncates to maxLen runes. This prevents terminal injection from rogue
// mDNS/DNS-SD advertisers. The rule is tui.StripControl's, which this package
// cannot import.
func sanitiseNetworkString(s string, maxLen int) string {
	s = ansiEscapeRE.ReplaceAllString(s, "")
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r) {
			b.WriteRune(r)
		}
	}
	s = strings.TrimSpace(b.String())
	if maxLen > 0 {
		runes := []rune(s)
		if len(runes) > maxLen {
			s = string(runes[:maxLen])
		}
	}
	return s
}

func setLANNetworkInterface(dev *models.LANDevice, interfaceName, displayName, linkSpeed string) {
	interfaceName = strings.TrimSpace(sanitiseNetworkString(interfaceName, 64))
	if interfaceName == "" {
		return
	}

	dev.NetworkInterface = interfaceName
	if dev.USB == "" {
		dev.USB = usbConnectionSummary(interfaceName, sanitiseNetworkString(displayName, 64), sanitiseNetworkString(linkSpeed, 32))
	}
}

func usbConnectionSummary(interfaceName, displayName, linkSpeed string) string {
	if !looksLikeUSBConnection(interfaceName, displayName) {
		return ""
	}

	label := interfaceName
	if displayName != "" && !strings.EqualFold(displayName, interfaceName) {
		label = fmt.Sprintf("%s (%s)", displayName, interfaceName)
	}
	if linkSpeed != "" {
		return label + " " + linkSpeed
	}
	return label
}

// looksLikeUSBConnection reports whether an interface is a USB link to a Wendy
// device. On Linux the USB identity decides; elsewhere only the interface and
// display names are available.
func looksLikeUSBConnection(interfaceName, displayName string) bool {
	if usbGadgetIdentityFn != nil {
		return usbGadgetIdentityFn(strings.TrimSpace(interfaceName))
	}
	name := strings.ToLower(strings.TrimSpace(interfaceName))
	display := strings.ToLower(strings.TrimSpace(displayName))
	combined := name + " " + display

	switch {
	case strings.Contains(combined, "wendy"):
		return true
	case strings.Contains(combined, "usb"):
		return true
	case strings.Contains(combined, "rndis"):
		return true
	case strings.Contains(combined, "ndis"):
		return true
	case strings.Contains(combined, "ecm"):
		return true
	case strings.Contains(combined, "ncm"):
		return true
	case strings.Contains(combined, "gadget"):
		return true
	case strings.HasPrefix(name, "enx"):
		return true
	default:
		return false
	}
}
