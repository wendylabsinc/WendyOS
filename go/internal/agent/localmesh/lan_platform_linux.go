//go:build linux

package localmesh

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func tcpLANCarrier(name string) string {
	_, carrier, ok := classifyLANCarrier(name, "/sys/class/net", true, true, managedWiFi)
	if !ok {
		return "tcp"
	}
	return carrier
}

func scanLANInterfaces(ethernet, wifi bool) (lanScan, error) {
	return scanLANAddresses(ethernet, wifi, false)
}

func scanLANAddresses(ethernet, wifi, includeIPv6 bool) (lanScan, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return lanScan{}, err
	}
	result := lanScan{hardware: make(map[string]bool, 2)}
	if wifi {
		// A PHY can exist without a station interface, for example while Wi-Fi
		// is administratively down. That is waiting, not missing hardware.
		phys, err := os.ReadDir("/sys/class/ieee80211")
		result.hardware[CarrierInfrastructureWiFi] = len(phys) > 0 || (err != nil && !os.IsNotExist(err))
	}
	for _, iface := range interfaces {
		cost, transport, physical := classifyLANCarrier(iface.Name, "/sys/class/net", ethernet, wifi, func(string) bool { return true })
		if physical {
			result.hardware[transport] = true
		}
		if iface.Flags&(net.FlagUp|net.FlagRunning|net.FlagMulticast) != net.FlagUp|net.FlagRunning|net.FlagMulticast {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		eligible := physical && (transport != CarrierInfrastructureWiFi || managedWiFi(iface.Name))
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			if ethernet {
				if usb, ok := usbLANInterface(iface, ipnet); ok {
					result.hardware[CarrierEthernet] = true
					result.interfaces = append(result.interfaces, usb)
				}
			}
			ip := ipnet.IP.To4()
			if !eligible || ip == nil || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() {
				continue
			}
			result.interfaces = append(result.interfaces, lanInterface{iface: iface, ip: append(net.IP(nil), ip...), net: ipnet, cost: cost, transport: transport})
		}
		if includeIPv6 && eligible {
			link := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: iface.Index}}
			addresses, err := netlink.AddrList(link, netlink.FAMILY_V6)
			if err != nil {
				continue
			}
			for _, address := range addresses {
				if usableLANIPv6(address) {
					result.interfaces = append(result.interfaces, lanInterface{
						iface: iface, ip: address.IP, net: address.IPNet, cost: cost, transport: transport,
					})
				}
			}
		}
	}
	return result, nil
}

func usableLANIPv6(address netlink.Addr) bool {
	const unavailable = unix.IFA_F_TENTATIVE | unix.IFA_F_DADFAILED | unix.IFA_F_DEPRECATED
	return address.IPNet != nil && address.Flags&unavailable == 0 &&
		address.IP.To16() != nil && address.IP.To4() == nil &&
		(address.IP.IsGlobalUnicast() || address.IP.IsLinkLocalUnicast())
}

func classifyLANInterface(name, sysfs string, ethernet, wifi bool, isManaged func(string) bool) (uint16, bool) {
	cost, _, ok := classifyLANCarrier(name, sysfs, ethernet, wifi, isManaged)
	return cost, ok
}

func classifyLANCarrier(name, sysfs string, ethernet, wifi bool, isManaged func(string) bool) (uint16, string, bool) {
	carrier, err := physicalLANCarrier(name, sysfs)
	if err == nil {
		switch carrier {
		case CarrierInfrastructureWiFi:
			if wifi && isManaged(name) {
				return WiFiLinkCost, carrier, true
			}
		case CarrierEthernet:
			if ethernet {
				return EthernetLinkCost, carrier, true
			}
		}
	}
	return 0, "", false
}

func physicalLANCarrier(name, sysfs string) (string, error) {
	base := filepath.Join(sysfs, name)
	for _, marker := range []string{"wireless", "phy80211"} {
		if _, err := os.Stat(filepath.Join(base, marker)); err == nil {
			return CarrierInfrastructureWiFi, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	kind, err := os.ReadFile(filepath.Join(base, "type"))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(kind)) != "1" {
		return "", nil
	}
	// Virtual bridges, TUNs and veths have no backing device.
	if _, err := os.Stat(filepath.Join(base, "device")); os.IsNotExist(err) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	return CarrierEthernet, nil
}

func managedWiFi(name string) bool {
	ok, _ := managedWiFiStatus(context.Background(), name)
	return ok
}

func managedWiFiStatus(parent context.Context, name string) (bool, error) {
	managed, associated, err := wifiLinkStatus(parent, name)
	return managed && associated, err
}

// wifiLinkStatus separates a station that is between access points from an
// interface in another mode, such as an access point.
func wifiLinkStatus(parent context.Context, name string) (managed, associated bool, err error) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	iw, err := exec.LookPath("iw")
	if err != nil {
		iw = "/usr/sbin/iw"
	}
	info, err := exec.CommandContext(ctx, iw, "dev", name, "info").Output()
	if err != nil {
		return false, false, err
	}
	for _, line := range strings.Split(string(info), "\n") {
		kind, ok := strings.CutPrefix(strings.TrimSpace(line), "type ")
		if !ok {
			continue
		}
		if kind != "managed" {
			return false, false, nil
		}
		link, err := exec.CommandContext(ctx, iw, "dev", name, "link").Output()
		if err != nil {
			return false, false, err
		}
		switch {
		case strings.Contains(string(link), "Connected to "):
			return true, true, nil
		case strings.Contains(string(link), "Not connected"):
			return true, false, nil
		default:
			return false, false, errors.New("unknown Wi-Fi association state")
		}
	}
	return false, false, errors.New("missing Wi-Fi interface type")
}

func bindToInterface(name string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var bindErr error
		if err := raw.Control(func(fd uintptr) {
			bindErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, name)
		}); err != nil {
			return err
		}
		return bindErr
	}
}

// IsPhysicalLANInterface reports whether the link is physical Ethernet or
// managed infrastructure Wi-Fi, independent of enabled overlay carriers.
func IsPhysicalLANInterface(ctx context.Context, name string) (bool, error) {
	physical, ready, err := PhysicalLANLink(ctx, name)
	return physical && ready, err
}

// PhysicalLANLink also reports a physical link that cannot carry traffic at
// the moment: a Wi-Fi station that is not associated.
func PhysicalLANLink(ctx context.Context, name string) (physical, ready bool, err error) {
	carrier, err := physicalLANCarrier(name, "/sys/class/net")
	if err != nil {
		return false, false, err
	}
	if carrier == CarrierInfrastructureWiFi {
		return wifiLinkStatus(ctx, name)
	}
	return carrier == CarrierEthernet, carrier == CarrierEthernet, nil
}
