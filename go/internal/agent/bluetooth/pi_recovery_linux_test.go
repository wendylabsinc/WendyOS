//go:build linux

package bluetooth

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestPiRecoveryRequiresSustainedSilence(t *testing.T) {
	for _, mode := range []string{"stalled", "replies", "new event", "no commands", "counter reset", "adapter changed", "gap", "other failure", "busy", "late reply", "late link", "cancelled", "too fast"} {
		t.Run(mode, func(t *testing.T) {
			var r PiRecovery
			var calls int
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Unix(100, 0)
			s := hciSample{address: "01:02:03:04:05:06", commands: 495821, events: 1311344, received: 92190693}
			for i := range 10 {
				s.commands++
				now = now.Add(7 * time.Second)
				if mode == "too fast" {
					now = now.Add(-2 * time.Second)
				}
				if i == 5 {
					switch mode {
					case "replies":
						s.received++
					case "new event":
						s.events++
					case "no commands":
						s.commands--
					case "counter reset":
						s.commands = 1
					case "adapter changed":
						s.address = "11:22:33:44:55:66"
					case "gap":
						now = now.Add(time.Minute)
					case "other failure":
						r.Observe(ctx, false, zap.NewNop())
					}
				}
				reads := 0
				r.observe(ctx, zap.NewNop(), now, func() (hciSample, error) {
					reads++
					if mode == "busy" && i == 5 || mode == "late link" && reads == 2 {
						return hciSample{}, errors.New("link present")
					}
					if mode == "late reply" && reads == 2 {
						s.received++
					}
					if mode == "cancelled" && i == 9 {
						cancel()
					}
					return s, nil
				}, func(got hciSample) error {
					if i != 9 || got != s {
						t.Fatalf("unexpected recovery at %d: %v", i, got)
					}
					calls++
					return nil
				})
			}
			want := 0
			if mode == "stalled" {
				want = 1
			}
			if calls != want {
				t.Fatalf("got %d recovery calls, want %d", calls, want)
			}
		})
	}
}

func TestPiRecoveryCountsPendingLinks(t *testing.T) {
	info := make([]byte, hciDevInfoSize)
	copy(info[10:16], []byte{6, 5, 4, 3, 2, 1})
	binary.LittleEndian.PutUint32(info[60:], 495821)
	binary.LittleEndian.PutUint32(info[64:], 1311344)
	binary.LittleEndian.PutUint32(info[84:], 92190693)
	list := make([]byte, hciConnListHdrSize+hciConnInfoSize)
	got, err := controllerSample(info, list)
	want := hciSample{address: "01:02:03:04:05:06", commands: 495821, events: 1311344, received: 92190693}
	if err != nil || got != want {
		t.Fatalf("sample %+v, %v", got, err)
	}
	binary.LittleEndian.PutUint16(list[2:], 1)
	if _, err := controllerSample(info, list); err == nil {
		t.Fatal("ignored pending connection")
	}
}

// Run the actual service script against a synthetic sysfs tree. The stand-in
// for hciconfig records the first mutation. The printf stub simulates the
// driver's sysfs link disappearing and returning across the two writes.
func TestPiRebindGuards(t *testing.T) {
	for _, mode := range []string{"idle", "interrupted", "wrong driver", "wrong board", "blocked", "powered off", "discovering", "advertising", "connected", "query failed", "received", "already attempted", "wrong address"} {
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
    if [ "$#" = 1 ]; then echo 'RX bytes:123 acl:0'; return; fi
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
			cmd := exec.Command("/bin/sh", "-c", stub+script, "test", address, rx)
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
			if mode != "idle" {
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
