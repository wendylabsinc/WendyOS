package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

func TestUSBThermalConsumerStableBackend(t *testing.T) {
	svc, fake := newUSBThermalTestService(t)
	// A stale device number can now identify a physical V4L2 camera. A named
	// thermal source must still select the vendor backend, never that node.
	svc.globDevices = func() ([]string, error) { return []string{"/dev/video88"}, nil }
	id, src, err := svc.resolveCameraSource(usbThermalHubKeyPrefix + testThermalStableID)
	if err != nil || id != 88 || src.kind != sourceUSBThermal {
		t.Fatalf("resolved %d %+v %v", id, src, err)
	}
	key, err := svc.cameraConsumerKey(src, id)
	if err != nil || key == src.key {
		t.Fatalf("missing registered shared producer: %q %v", key, err)
	}
	fake.plug()
	if _, _, err := svc.resolveCameraSource(src.key); err == nil {
		t.Fatal("disconnected USB source selected another camera")
	}
}

func TestUSBThermalDataDiscovery(t *testing.T) {
	svc, _ := newUSBThermalTestService(t)
	adapter := &cameraDataAdapter{video: svc}
	sources := adapter.Discover(context.Background())
	count := 0
	for _, source := range sources {
		if source.ID == usbThermalHubKeyPrefix+testThermalStableID {
			count++
			if source.Kind != "camera" || !source.Healthy {
				t.Fatalf("%+v", source)
			}
		}
	}
	if count != 1 {
		t.Fatalf("USB sources=%d: %+v", count, sources)
	}
	_, notes := buildStreamRequest(88, videoSource{kind: sourceUSBThermal}, &data.SourceCapture{MaxResolution: "128x96"})
	if len(notes) != 1 {
		t.Fatalf("missing fixed measurement layout note: %v", notes)
	}
}

func TestUSBThermalNativeDemandAndPictureGeometry(t *testing.T) {
	h := newCSHarness(t)
	fake := newFakeUSBThermal()
	useFakeUSBThermal(h.s, fake)
	t.Cleanup(h.s.stopUSBThermalNativeNodes)
	if err := h.s.ensureUSBThermalNativeNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := h.s.usbThermalNativePath(testThermalStableID)
	if path == "" || !h.s.IsShareNode(path) {
		t.Fatalf("missing native node %q", path)
	}
	nodes := h.openedNodes()
	if len(nodes) != 1 {
		t.Fatalf("native nodes=%d", len(nodes))
	}
	node := nodes[0]
	if node.mode.Width != 256 || node.mode.Height != 192 || node.mode.BytesPerLine != 512 || node.mode.Fourcc != "YUYV" {
		t.Fatalf("native preview must not contain stacked measurements: %+v", node.mode)
	}
	node.send(t, 0)
	if fake.pictureSubscriptions() != 0 || fake.subscriptions() != 0 {
		t.Fatal("idle native node claimed USB")
	}
	node.send(t, 1)
	eventually(t, "native picture subscriber", func() bool { return fake.pictureSubscriptions() == 1 })
	select {
	case fake.pics <- testPicture(80, time.Now()):
	case <-time.After(spWait):
		t.Fatal("picture blocked")
	}
	for {
		event := node.next(t)
		if event.kind == "frame" {
			if event.size != 256*192*2 {
				t.Fatalf("picture size %d", event.size)
			}
			break
		}
	}
	node.send(t, 0)
	eventually(t, "native release", func() bool { return fake.pictureSubscriptions() == 0 })
	node.send(t, 1)
	eventually(t, "native reopen", func() bool { return fake.pictureSubscriptions() == 1 })
	h.s.stopUSBThermalNativeNodes()
	eventually(t, "native shutdown release", func() bool { return fake.pictureSubscriptions() == 0 })
	if node.closes.Load() != 1 {
		t.Fatalf("node closed %d times", node.closes.Load())
	}
}

func TestUSBThermalDataRefusesMeasurementPreRoll(t *testing.T) {
	svc, fake := newUSBThermalTestService(t)
	adapter := &cameraDataAdapter{video: svc}
	sources := []data.Source{{ID: usbThermalHubKeyPrefix + testThermalStableID}}
	adapter.Arm("thermal-campaign", time.Second, sources)
	if fake.pictureSubscriptions() != 0 || fake.subscriptions() != 0 {
		t.Fatal("unsupported pre-roll started capture")
	}
	capture, err := adapter.Start(context.Background(), data.CaptureSession{CampaignKey: "thermal-campaign", Directory: t.TempDir()}, sources)
	if capture != nil || err == nil || !strings.Contains(err.Error(), "thermal measurement pre-roll is not supported") {
		t.Fatalf("capture=%v err=%v", capture, err)
	}
	adapter.Disarm("thermal-campaign")
	adapter.armedMu.Lock()
	blocked := adapter.thermalPreRoll["thermal-campaign"]
	adapter.armedMu.Unlock()
	if blocked {
		t.Fatal("disarm retained rejected configuration")
	}
}

func TestUSBThermalNativeRecoversClosedEventSource(t *testing.T) {
	h := newCSHarness(t)
	fake := newFakeUSBThermal()
	useFakeUSBThermal(h.s, fake)
	t.Cleanup(h.s.stopUSBThermalNativeNodes)
	if err := h.s.ensureUSBThermalNativeNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	old := h.openedNodes()[0]
	h.s.usbThermalNative.mu.Lock()
	done := h.s.usbThermalNative.nodes[testThermalStableID].done
	h.s.usbThermalNative.mu.Unlock()
	close(old.counts)
	select {
	case <-done:
	case <-time.After(spWait):
		t.Fatal("pump did not terminate")
	}
	if err := h.s.ensureUSBThermalNativeNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	nodes := h.openedNodes()
	if len(nodes) != 2 || old.closes.Load() != 1 || nodes[1].path != old.path {
		t.Fatalf("did not reopen retained node: opens=%d closes=%d", len(nodes), old.closes.Load())
	}
	nodes[1].send(t, 1)
	eventually(t, "recovered native subscription", func() bool { return fake.pictureSubscriptions() == 1 })
}

func TestUSBThermalDataDisconnectedSelectionFailsVisibly(t *testing.T) {
	svc, fake := newUSBThermalTestService(t)
	adapter := &cameraDataAdapter{video: svc}
	sources := []data.Source{{ID: usbThermalHubKeyPrefix + testThermalStableID}}
	fake.plug()
	capture, err := adapter.Start(context.Background(), data.CaptureSession{Directory: t.TempDir()}, sources)
	if capture != nil || err == nil || !strings.Contains(err.Error(), "disconnected") {
		t.Fatalf("missing selected source was silently skipped: %v %v", capture, err)
	}
	adapter.Arm("offline-preroll", time.Second, sources)
	capture, err = adapter.Start(context.Background(), data.CaptureSession{CampaignKey: "offline-preroll", Directory: t.TempDir()}, sources)
	if capture != nil || err == nil || !strings.Contains(err.Error(), "pre-roll is not supported") {
		t.Fatalf("offline pre-roll configuration was bypassed: %v %v", capture, err)
	}
}
