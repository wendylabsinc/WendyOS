package containerd

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/trustedkeys"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

type recordingAudioProvider struct {
	AppDataSocketProvider
	scope *appconfig.Entitlement
}

func (p *recordingAudioProvider) EnsureRecordingAudio(appID, service string, grants []appconfig.Entitlement) (string, error) {
	scope, err := appconfig.RecordingAudioGrant(appID, service, grants)
	p.scope = scope
	return "scoped", err
}

func TestRecordingAudioRestore(t *testing.T) {
	const app = appconfig.RoomTranscriptsAppID
	grant := appconfig.Entitlement{Type: appconfig.EntitlementRecordingAudio, Campaign: "sample", Revision: strings.Repeat("a", 64), Allowlist: []string{
		"audio:sensor-link:alpha:microphone", "audio:sensor-link:beta:microphone", "audio:alsa_input.usb-Test-02.analog-stereo",
	}}
	grants := []appconfig.Entitlement{grant, {Type: appconfig.EntitlementEpisodeWrite}}
	labels := wendyLabels(app, "", "1", nil, grants, "", nil)
	restored := parseEntitlementsFromAnnotations(labels)
	cfg := &appconfig.AppConfig{AppID: app, Entitlements: restored}
	if entitlementRoleError(trustedkeys.WithCallerRole(context.Background(), trustedkeys.RoleNone), cfg) == nil {
		t.Fatal("closed device accepted recording-audio without a trusted key")
	}
	if err := entitlementRoleError(trustedkeys.WithCallerRole(context.Background(), trustedkeys.RoleOperator), cfg); err != nil {
		t.Fatal(err)
	}
	p := new(recordingAudioProvider)
	if dir, err := ensureDataSockets(p, app, "", restored); err != nil || dir != "scoped" || !reflect.DeepEqual(p.scope, &grant) {
		t.Fatalf("restore lost permission scope: %v %v %v", dir, p.scope, err)
	}
	if _, err := ensureDataSockets(nil, app, "", restored); err == nil {
		t.Fatal("plain data provider accepted scoped audio")
	}
	delete(labels, appconfig.EntitlementAnnotationKeyPrefix+grant.Type)
	if _, err := ensureDataSockets(p, app, "", parseEntitlementsFromAnnotations(labels)); err == nil {
		t.Fatal("unscoped restore succeeded")
	}
}
