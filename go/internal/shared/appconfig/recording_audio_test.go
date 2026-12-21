package appconfig

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestRecordingAudioGrant(t *testing.T) {
	write := Entitlement{Type: EntitlementEpisodeWrite}
	grant := Entitlement{Type: EntitlementRecordingAudio, Campaign: "sample", Revision: strings.Repeat("a", 64), Allowlist: []string{
		"audio:sensor-link:alpha:microphone", "audio:sensor-link:beta:microphone", "audio:alsa_input.usb-Test-02.analog-stereo",
	}}
	cfg := AppConfig{AppID: RoomTranscriptsAppID, Entitlements: []Entitlement{write, grant, {Type: EntitlementGPU}}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if warnings := ValidateJSON(encoded); len(warnings) > 0 {
		t.Fatal(warnings)
	}
	if restored := ParseEntitlementAnnotation(grant.Type, EntitlementAnnotationValue(grant)); !reflect.DeepEqual(restored, grant) {
		t.Fatalf("restore lost recording restriction: %#v", restored)
	}
	if err := cfg.ValidateComposeCompanion(); err == nil {
		t.Fatal("multi-service access must be denied")
	}
	reject := func(app, svc string, entries ...Entitlement) {
		t.Helper()
		bad := AppConfig{AppID: app, ServiceName: svc, Entitlements: entries}
		if err := bad.Validate(); err == nil {
			t.Fatalf("invalid recording access accepted: %#v", bad)
		}
	}
	reject("unrelated.app", "", write, grant)
	reject(cfg.AppID, "worker", write, grant)
	reject(cfg.AppID, "", write)
	reject(cfg.AppID, "", grant)
	reject(cfg.AppID, "", write, grant, grant)
	reject(cfg.AppID, "", write, grant, Entitlement{Type: EntitlementAudio})
	reject(cfg.AppID, "", write, grant, Entitlement{Type: EntitlementNetwork})
	reject(cfg.AppID, "", grant, Entitlement{Type: EntitlementEpisodeWrite, Streams: map[string]RecordingStream{"other": {Mode: "lightweight", MediaType: "text/plain"}}})
	for _, ids := range [][]string{nil, {"*"}, {"audio:*"}, {"audio:34"}, {"audio:c,extra"}, {"audio:foo", "audio:foo"}, {"audio:1a", "audio:2a", "audio:3a", "audio:4a"}} {
		g := grant
		g.Allowlist = ids
		reject(cfg.AppID, "", write, g)
	}
	for _, name := range []string{"", "*", "..", "a,b", "bad name"} {
		g := grant
		g.Campaign = name
		reject(cfg.AppID, "", write, g)
	}
	for _, revision := range []string{"", grant.Revision[:8], strings.Repeat("z", 64)} {
		g := grant
		g.Revision = revision
		reject(cfg.AppID, "", write, g)
	}
	old := AppConfig{AppID: "unrelated.app", Entitlements: []Entitlement{write, {Type: EntitlementAudio}}}
	if err := old.Validate(); err != nil {
		t.Fatalf("unrelated apps changed: %v", err)
	}
}
