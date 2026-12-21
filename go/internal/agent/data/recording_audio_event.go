package data

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

var (
	invalidAudioEvent = errors.New("invalid targeted audio observation")
	targetUnavailable = errors.New("target campaign episode unavailable")
	soundScore        = regexp.MustCompile(`^(0(\.[0-9]{1,6})?|1(\.0{1,6})?)$`)
)

func audioEventValue(name string, v map[string]any) bool {
	if len(v) != 6 || v["kind"] != name {
		return false
	}
	switch name {
	case "speech.transcript":
		text, _ := v["text"].(string)
		return (v["language"] == "nl" || v["language"] == "en") && utf8.ValidString(text) && len(text) <= 1024 && strings.TrimSpace(text) != ""
	case "sound.detected":
		score, _ := v["score"].(string)
		switch v["label"] {
		case "baby_cry", "dog_bark", "cat_meow", "doorbell", "knock":
			return soundScore.MatchString(score)
		}
	}
	return false
}

// Record persists only observations from PCM actually sent under this grant.
// It bypasses the broadcast journal, pre-roll, inference triggers and inbox.
func (g *RecordingAudioGrant) Record(rec ApplicationRecord) error {
	receipt, err := readBootTime()
	if err != nil {
		return targetUnavailable
	}
	return g.recordAt(rec, receipt, time.Now().UnixMilli(), readBootIDForAcceptance())
}

func (g *RecordingAudioGrant) recordAt(rec ApplicationRecord, receipt, now int64, boot string) error {
	t := rec.Target
	v, ok := rec.Value.(map[string]any)
	if rec.Version != 1 || rec.Type != "campaign_event" || t == nil || t.Campaign != g.campaign || t.Revision != g.revision || t.Episode == "" ||
		rec.ClientBootID != boot || boot == "" || boot == "unavailable" || rec.Model != "" || rec.Attributes != nil || rec.Inputs != nil ||
		!ok || !audioEventValue(rec.Name, v) {
		return invalidAudioEvent
	}
	microphone, _ := v["microphone"].(string)
	source := g.sources[microphone]
	first, _ := v["start_unix_ms"].(string)
	last, _ := v["end_unix_ms"].(string)
	start, errStart := strconv.ParseInt(first, 10, 64)
	end, errEnd := strconv.ParseInt(last, 10, 64)
	age := receipt - rec.ClientBootNanos
	if source == nil || rec.ClientBootNanos <= 0 || age < 0 || age > int64(32*time.Second) ||
		errStart != nil || errEnd != nil || strconv.FormatInt(start, 10) != first || strconv.FormatInt(end, 10) != last ||
		start <= 0 || end <= start || end-start > 12_000 || start < now-age/1e6-1000 || start > now-age/1e6+1000 ||
		!source.received(t.Episode, boot, rec.ClientBootNanos, (end-start)*1e6) {
		return invalidAudioEvent
	}

	m := g.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recordedAudio.Load() != g {
		return targetUnavailable
	}
	// Prefer the exact recording while it is still accepting records. After
	// seal use only a newer continuous episode of this same campaign revision.
	// Its signed offset still refers to capture time, never to inference time.
	a := m.active[g.campaign]
	for _, drain := range m.sealing {
		if drain.manifest.ID == t.Episode {
			a = drain
			break
		}
	}
	if a == nil || !a.continuous || !a.capturesApplications || a.manifest.BootID != boot ||
		a.manifest.Trigger.Reason != "continuous" || a.manifest.Trigger.CampaignName != g.campaign ||
		a.manifest.Trigger.CampaignRevision != g.revision || a.manifest.RequestBootNanos > receipt ||
		(a.manifest.ID != t.Episode && a.manifest.RequestBootNanos <= rec.ClientBootNanos) {
		return targetUnavailable
	}

	value := make(map[string]any, len(v)+1)
	for k, item := range v {
		value[k] = item
	}
	value["episode_id"] = t.Episode
	rec.Target, rec.Type, rec.Value = nil, "event", value
	row := storedApplicationRecord{ApplicationRecord: rec, AppID: appconfig.RoomTranscriptsAppID, AgentReceiptBootNanos: receipt,
		ClientTimestampAccepted: true, EpisodeNanos: rec.ClientBootNanos - a.manifest.RequestBootNanos}
	b, err := json.Marshal(row)
	if err != nil || appendJSONL(filepath.Join(a.dir, "events.jsonl"), b) != nil {
		return errors.New("cannot record targeted audio observation")
	}
	for i := range a.manifest.Sources {
		if a.manifest.Sources[i].Source.ID == "applications" {
			a.manifest.Sources[i].Count++
		}
	}
	return nil
}
