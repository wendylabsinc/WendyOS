package containerd

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
)

// A camera app made by an earlier agent on a Jetson was allowed the whole misc
// device major, because /dev/nvmap is on it. Its next start must drop that, and
// only a camera app's start may touch the rule.
func TestDeviceRefresh_CameraAppLosesTheWholeMiscMajor(t *testing.T) {
	withoutHostAccelerators(t)
	spec := localoci.DefaultSpec("/rootfs", nil)
	misc := int64(10)
	spec.Linux.Resources.Devices = append(spec.Linux.Resources.Devices,
		localoci.LinuxDeviceCgroup{Allow: true, Type: "c", Major: &misc, Access: "rw"})
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}

	for entitlement, wantDropped := range map[string]bool{"camera": true, "video": true, "persist": false} {
		t.Run(entitlement, func(t *testing.T) {
			client, ctr, store := loadDeviceSpecContainer(t, raw)
			labels := map[string]string{"sh.wendy/entitlement." + entitlement: ""}
			if wantDropped {
				store.updateErr = errors.New("write failed")
				if err := client.refreshAcceleratorAccessForStart(t.Context(), ctr, "app", labels); !errors.Is(err, store.updateErr) {
					t.Fatalf("expected mandatory camera write failure, got %v", err)
				}
				store.updateErr = nil
			}
			if err := client.refreshAcceleratorAccessForStart(context.Background(), ctr, "app", labels); err != nil {
				t.Fatal(err)
			}
			var saved localoci.Spec
			if err := json.Unmarshal(store.record.Spec.GetValue(), &saved); err != nil {
				t.Fatal(err)
			}
			holdsWholeMajor := false
			for _, rule := range saved.Linux.Resources.Devices {
				if rule.Allow && rule.Major != nil && *rule.Major == misc && rule.Minor == nil {
					holdsWholeMajor = true
				}
			}
			if holdsWholeMajor == wantDropped {
				t.Fatalf("saved spec allows the whole misc major: %v; want %v", holdsWholeMajor, !wantDropped)
			}
		})
	}
}
