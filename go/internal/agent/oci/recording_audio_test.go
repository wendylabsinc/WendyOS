package oci

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

func TestRecordingAudioHasOnlyTheDataSocket(t *testing.T) {
	grants := []appconfig.Entitlement{
		{Type: appconfig.EntitlementEpisodeWrite},
		{Type: appconfig.EntitlementRecordingAudio, Campaign: "sample", Revision: strings.Repeat("a", 64), Allowlist: []string{"audio:alsa:C920:0"}},
	}
	dir := listenInTempDir(t, "data.sock")
	apply := func(app string, entries []appconfig.Entitlement) *Spec {
		t.Helper()
		spec := DefaultSpec("/rootfs", []string{"/bin/true"})
		cfg := &appconfig.AppConfig{AppID: app, Entitlements: entries}
		if err := ApplyEntitlements(spec, cfg, ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		ApplyHostSockets(spec, cfg, ApplyOptions{DataSocketDir: dir})
		return spec
	}
	ordinary := apply("example.app", grants[:1])
	scoped := apply(appconfig.RoomTranscriptsAppID, grants)
	if !reflect.DeepEqual(scoped, ordinary) {
		t.Error("grant changed the container's devices, capabilities or mounts")
	}
	mount, ok := mountForDest(scoped, "/run/wendy/data")
	if !ok || !slices.Contains(mount.Options, "ro") || countEnv(scoped, "WENDY_DATA_SOCKET=/run/wendy/data/data.sock") != 1 {
		t.Error("missing app-private read-only data socket mount")
	}
	cfg := &appconfig.AppConfig{AppID: appconfig.RoomTranscriptsAppID, Entitlements: append(grants, appconfig.Entitlement{Type: appconfig.EntitlementAudio})}
	if err := ApplyEntitlements(scoped, cfg, ApplyOptions{}); err == nil {
		t.Fatal("granted raw audio")
	}
}
