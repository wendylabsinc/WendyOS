package usbgadget

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestEnrollmentRequiresObservedIPv4Ingress(t *testing.T) {
	local := &net.TCPAddr{IP: net.ParseIP("169.254.1.1")}
	remote := &net.TCPAddr{IP: net.ParseIP("169.254.1.2")}
	if _, err := EnrollmentDialer(local, remote); err == nil {
		t.Fatal("an IPv4 address alone established USB ingress")
	}
}

func TestActiveEthernetInterfaceUsesLinkedFunction(t *testing.T) {
	for _, function := range []string{"ncm.install", "ecm.install"} {
		t.Run(function, func(t *testing.T) {
			gadget := t.TempDir()
			instance := filepath.Join(gadget, "functions", function)
			config := filepath.Join(gadget, "configs", "c.1")
			for _, dir := range []string{instance, config} {
				if err := os.MkdirAll(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(instance, "ifname"), []byte("gadget7\n"), 0600); err != nil {
				t.Fatal(err)
			}
			udc := filepath.Join(gadget, "UDC")
			if err := os.WriteFile(udc, []byte("controller\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if activeEthernetInterface(gadget, "gadget7") {
				t.Fatal("unlinked Ethernet function admitted")
			}
			if err := os.Symlink(instance, filepath.Join(config, function)); err != nil {
				t.Fatal(err)
			}
			if !activeEthernetInterface(gadget, "gadget7") || activeEthernetInterface(gadget, "usb0") {
				t.Fatal("selected a different interface from the active Ethernet function")
			}
			if err := os.WriteFile(udc, []byte("\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if activeEthernetInterface(gadget, "gadget7") {
				t.Fatal("unbound gadget admitted")
			}
		})
	}
}
