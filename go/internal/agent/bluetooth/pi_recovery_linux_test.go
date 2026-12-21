//go:build linux

package bluetooth

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/board"
)

func TestPiRecoverySupported(t *testing.T) {
	for _, model := range []string{"raspberrypi,4-model-b", "raspberrypi,5-model-b", "raspberrypi,400", "raspberrypi,5-compute-module"} {
		b := board.Info{Kind: board.RaspberryPi, Compatible: []string{model}}
		want := model == "raspberrypi,4-model-b" || model == "raspberrypi,5-model-b"
		if piRecoverySupported(0, b) != want || piRecoverySupported(1, b) {
			t.Fatalf("unexpected support for %s", model)
		}
		b.Kind = board.Generic
		if piRecoverySupported(0, b) {
			t.Fatal("allowed non-Pi")
		}
	}
}

// Run the actual service script against a synthetic sysfs tree. The stand-in
// for hciconfig records the first mutation. The printf stub simulates the
// driver's sysfs link disappearing and returning across the two writes.
func TestPiRebindGuards(t *testing.T) {
	for _, mode := range []string{"idle", "pi5", "wrong uart", "no shutdown", "interrupted", "wrong driver", "wrong board", "blocked", "powered off", "discovering", "advertising", "connected", "query failed", "received", "already attempted", "wrong address"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			device := root + "/sys/bus/serial/devices/serial0-0"
			driver := root + "/sys/bus/serial/drivers/hci_uart_bcm"
			hci := root + "/sys/class/bluetooth/hci0"
			write := func(path, value string) {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(root+"/etc/wendyos/device-type", "BOARD=raspberry-pi-4\n")
			write(device+"/of_node/compatible", "brcm,bcm43438-bt\x00")
			write(device+"/compatible", "arm,pl011-axi\x00arm,pl011\x00")
			write(device+"/of_node/shutdown-gpios", "gpio")
			write(driver+"/bind", "")
			write(driver+"/unbind", "")
			write(hci+"/rfkill1/soft", "0")
			write(hci+"/rfkill1/hard", "0")
			write(root+"/run/stub", "")
			link := driver
			switch mode {
			case "wrong driver":
				link = root
			case "wrong board":
				write(root+"/etc/wendyos/device-type", "BOARD=raspberry-pi-3\n")
			case "wrong uart":
				write(device+"/compatible", "brcm,bcm7271-uart\x00")
			case "no shutdown":
				write(device+"/of_node/shutdown-gpios", "")
			case "pi5":
				write(device+"/compatible", "brcm,bcm7271-uart\x00")
				write(root+"/etc/wendyos/device-type", "BOARD=raspberry-pi-5\n")
			case "blocked":
				write(hci+"/rfkill1/hard", "1")
			case "already attempted":
				write(root+"/run/wendy-ble-recovery", "")
			}
			if err := os.Symlink(link, device+"/driver"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(device, hci+"/device"); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("/sys/", root+"/sys/", "/run/", root+"/run/", "/etc/", root+"/etc/").Replace(piRebind)
			const stub = `
busctl() {
    case "$6" in
      Address) echo 's "01:02:03:04:05:06"';;
      Powered) if [ "$MODE" = 'powered off' ]; then echo 'b false'; else echo 'b true'; fi;;
      Discovering) if [ "$MODE" = discovering ]; then echo 'b true'; else echo 'b false'; fi;;
      ActiveInstances) if [ "$MODE" = advertising ]; then echo 'y 1'; else echo 'y 0'; fi;;
      *) exit 2;;
    esac
}
hcitool() {
    echo 'Connections:'
    if [ "$MODE" = connected ]; then echo 'link'; fi
    if [ "$MODE" = 'query failed' ]; then return 1; fi
}
hciconfig() {
    if [ "$#" = 1 ]; then
        if [ "$MODE" = pi5 ]; then echo 'RX bytes:-393638260 acl:0'; else echo 'RX bytes:123 acl:0'; fi
        return
    fi
    touch "$ROOT/down"
}
printf() {
    command printf "$@"
    if [ "$1" = serial0-0 ]; then
        if [ -s "$driver/bind" ]; then
            ln -s "$driver" "$device/driver"
        else
            rm "$device/driver"
            if [ "$MODE" = interrupted ]; then kill -TERM $$; fi
        fi
    fi
}
`
			address, rx := "01:02:03:04:05:06", "123"
			if mode == "wrong address" {
				address = "11:22:33:44:55:66"
			}
			if mode == "received" {
				rx = "12"
			}
			signed := rx
			if mode == "pi5" {
				rx, signed = "3901329036", "-393638260"
			}
			cmd := exec.Command("/bin/sh", "-c", stub+script, "test", address, rx, signed)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "ROOT=" + root, "MODE=" + mode}
			out, err := cmd.CombinedOutput()
			_, down := os.Stat(root + "/down")
			if mode == "interrupted" {
				target, linkErr := os.Readlink(device + "/driver")
				if err == nil || linkErr != nil || target != driver {
					t.Fatalf("driver not restored on interruption: %v %v %s", err, linkErr, out)
				}
				return
			}
			if mode != "idle" && mode != "pi5" {
				if err == nil || !os.IsNotExist(down) {
					t.Fatalf("unsafe recovery: %v %s", err, out)
				}
				return
			}
			if err != nil || down != nil {
				t.Fatalf("recovery failed: %v %v %s", err, down, out)
			}
			for _, name := range []string{"unbind", "bind"} {
				data, err := os.ReadFile(driver + "/" + name)
				if err != nil || string(data) != "serial0-0" {
					t.Fatalf("%s: %q %v", name, data, err)
				}
			}
		})
	}
}
