package backend

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/native/host"
)

func newTestBackend() *Backend { return New(host.Services{}) }

// Preview and settings handles must retain the caller's identity policy.
func TestChildrenKeepHostServices(t *testing.T) {
	type testHost struct{ host.Services }
	services := &testHost{}
	b := New(services)
	preview := b.PreviewCreate()
	wifi := b.DeviceWiFiCreate("mesh:test", false)
	defer b.previewsReset(true)
	defer b.deviceWiFiReset(true)
	if b.preview(preview).backend.services != services || b.deviceWiFiSession(wifi).backend.services != services {
		t.Fatal("child session replaced host policy")
	}
}
