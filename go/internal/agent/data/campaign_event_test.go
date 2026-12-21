package data

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTargetedRoomObservation(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const app = "dev.wendy.digital-twin"
	const campaign = "demo"
	revision := strings.Repeat("a", 64)
	digest := strings.Repeat("b", 64)
	start := func(name, source string) Manifest {
		row, err := m.Start(StartOptions{Sources: []string{source}, Trigger: EpisodeTrigger{Reason: "continuous", CampaignName: name, CampaignRevision: revision}})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	stop := func(name string) []byte {
		row, err := m.Stop(name)
		if err != nil {
			t.Fatal(err)
		}
		content, err := os.ReadFile(filepath.Join(m.root, row.ID, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		return content
	}
	m.SetApplicationObserver(func(string, ApplicationRecord) { t.Error("emitted an application trigger") })
	selected := start(campaign, "applications")
	start("unrelated", "applications")
	start(AdHocEpisodeKey, "applications")
	excluded := start("excluded", "telemetry")
	target := CampaignEventTarget{Campaign: campaign, Revision: revision, Episode: selected.ID}
	value := map[string]any{"robot": "go2", "robot_id": "go2-" + digest[:24], "scan_key": digest[:16], "room_sha256": digest, "online": true,
		"status": "placed", "position": map[string]any{"x": 1.5, "y": 0.0, "z": -2.0}, "heading_deg": 90.0, "age_s": 0.2, "battery_percent": 0.0, "battery_age_s": 0.5}
	rec := ApplicationRecord{Version: 1, Type: "campaign_event", Name: "wendy.robot-site-pose.v1", Target: &target, Value: value}
	reject := func(id string, r ApplicationRecord) {
		t.Helper()
		if state, err := m.RecordApplication(id, r); err == nil || state != "rejected" {
			t.Fatalf("expected rejection, got %q %v", state, err)
		}
	}
	reject("unrelated.app", rec)
	for _, wrong := range []CampaignEventTarget{
		{}, {Campaign: "unrelated", Revision: revision, Episode: selected.ID},
		{Campaign: campaign, Revision: revision[:8], Episode: selected.ID},
		{Campaign: campaign, Revision: digest, Episode: selected.ID},
		{Campaign: campaign, Revision: revision, Episode: "rotated"},
		{Campaign: "excluded", Revision: revision, Episode: excluded.ID},
	} {
		r := rec
		r.Target = &wrong
		reject(app, r)
	}
	unscoped := rec
	unscoped.Target = nil
	reject(app, unscoped)
	unscoped.Type = "event"
	reject(app, unscoped)
	for field, invalid := range map[string]any{"raw": "packet", "serial": "sensitive", "room_sha256": revision,
		"online": false, "battery_percent": 101.0, "age_s": 5.0, "position": map[string]any{"x": 0.0, "z": 0.0}} {
		prev := value[field]
		value[field] = invalid
		reject(app, rec)
		if prev == nil {
			delete(value, field)
		} else {
			value[field] = prev
		}
	}
	if state, err := m.RecordApplication(app, rec); err != nil || state != "recorded" {
		t.Fatalf("record: %s %v", state, err)
	}
	var stored storedApplicationRecord
	if err := json.Unmarshal(stop(campaign), &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Type != "event" || stored.Target != nil || stored.AppID != app || stored.Name != rec.Name || stored.EpisodeNanos < 0 ||
		stored.Value.(map[string]any)["battery_percent"] != 0.0 {
		t.Fatalf("bad journal row: %+v", stored)
	}
	reject(app, rec)
	start(campaign, "applications") // same name and revision, different episode
	reject(app, rec)
	for _, name := range []string{"unrelated", AdHocEpisodeKey, campaign} {
		if len(stop(name)) != 0 {
			t.Fatalf("observation leaked into %q", name)
		}
	}
	if _, err := m.Stop("excluded"); err != nil {
		t.Fatal(err)
	}
	inbox, err := m.readDeviceEvents()
	if err != nil || len(inbox.Events) != 0 || len(m.preRoll) != 0 {
		t.Fatalf("global inbox or pre-roll received the event: %v", err)
	}
}
