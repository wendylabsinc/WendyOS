package discovery

import (
	"encoding/json"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestSerialDiscoveryObservesOwnerAndClassifiesFlashAsBusy(t *testing.T) {
	// This path has no tty. A successful identity must come from the owner,
	// even when another foreground command holds the gate.
	path := filepath.Join(t.TempDir(), "board")
	lease, err := serialsession.Acquire(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	l, err := lease.Listen()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var b [1]byte
		if _, err := io.ReadFull(c, b[:]); err != nil || b[0] != serialsession.Identify {
			return
		}
		c.Write(b[:])
		json.NewEncoder(c).Encode(liteclient.DeviceIdentity{ID: "camera", EnrolledDeviceID: "enrolled"})
	}()
	id, opened, err := probeIdentityFn(path)
	if err != nil || !opened || id.ID != "camera" || id.EnrolledDeviceID != "enrolled" {
		t.Fatalf("owner probe: %+v, %v, %v", id, opened, err)
	}
	l.Close()
	start := time.Now()
	id, opened, err = probeIdentityFn(path)
	if err == nil || opened || id != nil || time.Since(start) > time.Second {
		t.Fatalf("a reserved port was probed or marked unflashed: %+v, %v, %v", id, opened, err)
	}
}
