//go:build darwin || linux || windows

package liteinstall

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/espflash"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"github.com/wendylabsinc/wendy/go/litebuild"
)

func TestWizardReplay(t *testing.T) {
	model, err := litebuild.Load([]byte(`
attributes:
  board: {type: string, enum: [devkit, xiao]}
  chip: {type: string, enum: [esp32c6, esp32s3]}
  idf_version: {type: string, enum: ["6.0.3"]}
  idf_preview: {type: boolean}
  net: {type: boolean}
display:
  board: {priority: 1, values: {devkit: Development kit, xiao: XIAO}}
  net: {priority: 2, default: true, values: {true: Enabled, false: Disabled}}
rules:
  - if: board == "devkit"
    set: {chip: esp32c6}
  - else:
    set: {chip: esp32s3}
  - if: chip == "esp32c6" || chip == "esp32s3"
    set: {idf_version: "6.0.3", idf_preview: false}
  - if: net
    sdkconfig: CONFIG_NET=y
  - if: net && board == "devkit"
    warn: {id: w1, message: Networking enabled.}
`), "test")
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{}
	q, c, err := configure(model, "commit", answers)
	if err != nil || c != nil || q.Name != "board" || q.Version != "commit" || !slices.Equal(q.Options, []string{"Development kit", "XIAO"}) {
		t.Fatalf("board = %+v, %v", q, err)
	}
	answers[q.Name] = q.Options[0]
	q, c, err = configure(model, q.Version, answers)
	if err != nil || c != nil || q.Name != "net" || q.Default != "Enabled" {
		t.Fatalf("net = %+v, %v", q, err)
	}
	answers[q.Name] = q.Default
	q, c, err = configure(model, q.Version, answers)
	if err != nil || q.Name != "" || c.chip != espflash.ESP32C6 || !strings.Contains(q.Title, "ESP-IDF v6.0.3") || !slices.Equal(q.Warnings, []string{"Networking enabled."}) {
		t.Fatalf("final = %+v, %v", q, err)
	}
	if len(answers) != 2 || !slices.Contains(c.plan.Configure, "board=devkit") || !slices.Contains(c.plan.Configure, "net=true") {
		t.Fatalf("answers %v, inputs %v", answers, c.plan.Configure)
	}
	answers["chip"] = "esp32s3"
	if _, _, err := configure(model, q.Version, answers); err == nil {
		t.Fatal("accepted hidden attribute")
	}
	delete(answers, "chip")
	answers["board"] = "obsolete"
	if _, _, err := configure(model, q.Version, answers); err == nil {
		t.Fatal("accepted stale answer")
	}
}

func TestPortRequiresConfirmedAttachment(t *testing.T) {
	old := target{info: discovery.SerialPortInfo{Port: "serial", ConnectionTime: time.Unix(5, 0)}, board: serialsession.Board{Port: "serial", ID: "port:serial"}}
	for _, id := range []string{"port:serial", "usb:1234:board"} {
		old.board.ID = id
		available := []target{old}
		if _, err := selectTarget(available, old.info.Port); err == nil {
			t.Fatal("accepted path alone")
		}
		if _, err := selectTarget(available, old.selection()); err != nil {
			t.Fatal(err)
		}
		available[0].info.ConnectionTime = time.Unix(7, 0)
		if err := old.checkReserved(old.info.Port, func() ([]target, error) { return available, nil }); err == nil {
			t.Fatal("accepted replacement while waiting for reservation")
		}
		if _, err := selectTarget(available, old.selection()); err == nil {
			t.Fatal("accepted replacement")
		}
	}
}

func TestConfigureInMemory(t *testing.T) {
	data := make([]byte, 0x11000)
	entry := data[litefirmware.TableOffset:]
	binary.LittleEndian.PutUint16(entry, litefirmware.EntryMagic)
	binary.LittleEndian.PutUint32(entry[4:], 0x10000)
	binary.LittleEndian.PutUint32(entry[8:], 4096)
	copy(entry[12:], "wendy_conf")
	image := litefirmware.NewImage(data)
	if err := configureImage(image, "board", "wifi", "passphrase"); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(image.Bytes()[0x10000:], []byte("WYC0")) || !bytes.Contains(image.Bytes(), []byte("passphrase")) || bytes.Contains(data, []byte("passphrase")) {
		t.Fatal("configuration must only modify the in-memory image")
	}
}

func TestCancellationBeforeDiscovery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Install(ctx, nil, "version", "port", "", "", "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Install: %v", err)
	}
	if err := Build(ctx, nil, "", nil); err == nil {
		t.Fatal("accepted unpinned build")
	}
}

func TestPostBuildAttachmentAndBoot(t *testing.T) {
	selected := target{info: discovery.SerialPortInfo{Port: "serial", ConnectionTime: time.Unix(4, 0)}, board: serialsession.Board{ID: "usb:1234:board"}}
	current := selected
	if err := selected.recheck([]target{current}); err != nil {
		t.Fatal(err)
	}
	current.info.ConnectionTime = time.Unix(5, 0)
	if err := selected.recheck([]target{current}); err == nil {
		t.Fatal("accepted a new attachment with the same USB identity")
	}
	if err := selected.recheck(nil); err == nil {
		t.Fatal("accepted a detached board")
	}
	fw := firmware{version: "1.2.3", profile: "selected"}
	info := liteclient.BuildInfo{OSVersion: fw.version, BuildProfile: fw.profile}
	if err := fw.verify(&info); err != nil {
		t.Fatal(err)
	}
	info.BuildProfile = "another"
	if err := fw.verify(&info); err == nil {
		t.Fatal("accepted another build profile")
	}
	info.BuildProfile = fw.profile
	info.OSVersion = "1.2.2"
	if err := fw.verify(&info); err == nil {
		t.Fatal("accepted another version")
	}
}

func TestPortLabelPreservesSerial(t *testing.T) {
	board := target{
		info:  discovery.SerialPortInfo{Port: "/dev/cu.usbmodem101", Transport: discovery.SerialTransportNativeUSB},
		board: serialsession.Board{ID: "usb:303a:01:02:03:04:05:06"},
	}
	port := board.port()
	if port.ID != board.selection() || port.Label != "cu.usbmodem101 · USB · 01:02:03:04:05:06" {
		t.Fatalf("unexpected port %+v", port)
	}
}
