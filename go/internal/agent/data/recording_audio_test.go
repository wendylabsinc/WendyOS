package data

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
)

const (
	tapMic   = "audio:sensor-link:alpha:microphone"
	tapOther = "audio:alsa:C920:0"
	tapStart = int64(20 * time.Second)
	tapWall  = int64(1_800_000_000_000)
)

func tapEpisode(t *testing.T, name, id, revision string, origin int64) *activeEpisode {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return &activeEpisode{key: name, dir: dir, continuous: true, capturesApplications: true,
		manifest: Manifest{ID: id, BootID: "boot", RequestBootNanos: origin,
			Trigger: EpisodeTrigger{CampaignName: name, CampaignRevision: revision, Reason: "continuous"},
			Sources: []SourceStats{{Source: Source{ID: "applications"}}, {Source: Source{ID: tapMic, Kind: "audio"}}}}}
}

func tapFixture(t *testing.T) (*RecordingAudioGrant, *RecordingAudioReader, CaptureSession) {
	t.Helper()
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.SetApplicationObserver(func(string, ApplicationRecord) { t.Error("private observation triggered another campaign") })
	scope := appconfig.Entitlement{Type: appconfig.EntitlementRecordingAudio, Campaign: "sample", Revision: strings.Repeat("a", 64), Allowlist: []string{tapMic, tapOther}}
	m.active[scope.Campaign] = tapEpisode(t, scope.Campaign, "original", scope.Revision, tapStart-10_000_000)
	session, ok := m.ActiveSession(scope.Campaign)
	if !ok {
		t.Fatal("missing session")
	}
	grant, err := m.GrantRecordingAudio(appconfig.RoomTranscriptsAppID, "", []appconfig.Entitlement{scope, {Type: appconfig.EntitlementEpisodeWrite}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(grant.Close)
	reader, err := grant.Subscribe(scope.Campaign, scope.Revision, tapMic)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reader.Close)
	return grant, reader, session
}

func TestRecordingAudioTap(t *testing.T) {
	grant, r, s := tapFixture(t)
	for _, args := range [][3]string{
		{"other", grant.revision, tapMic}, {grant.campaign, grant.revision[:8], tapMic},
		{grant.campaign, grant.revision, "audio:*"}, {grant.campaign, grant.revision, tapMic}, // second reader
	} {
		if _, err := grant.Subscribe(args[0], args[1], args[2]); err == nil {
			t.Errorf("accepted subscription %v", args)
		}
	}
	pcm := []byte{1, 2, 3, 4}
	m := grant.manager
	other := tapEpisode(t, "other", "another", grant.revision, 1)
	m.active["other"] = other
	wrong, _ := m.ActiveSession("other")
	wrong.PublishRecordedAudio(tapMic, tapStart, pcm)
	s.PublishRecordedAudio(tapOther, tapStart, pcm)
	s.PublishRecordedAudio(tapMic, tapStart, pcm[:1])
	s.PublishRecordedAudio(tapMic, tapStart, make([]byte, 9602))
	original := m.active[grant.campaign]
	for _, mutate := range []func(*activeEpisode){
		func(a *activeEpisode) { a.manifest.Trigger.CampaignRevision = strings.Repeat("b", 64) },
		func(a *activeEpisode) { a.manifest.Trigger.Reason = "manual" },
		func(a *activeEpisode) { a.continuous = false },
		func(a *activeEpisode) { a.capturesApplications = false },
		func(a *activeEpisode) { a.manifest.BootID = "unavailable" },
	} {
		a := *original
		mutate(&a)
		m.active[grant.campaign] = &a
		bad, _ := m.ActiveSession(grant.campaign)
		bad.PublishRecordedAudio(tapMic, tapStart, pcm)
	}
	m.active[grant.campaign] = original
	if len(r.Frames()) != 0 {
		t.Fatal("unapproved PCM leaked")
	}
	s.PublishRecordedAudio(tapMic, tapStart, pcm)
	pcm[0] = 0
	select {
	case f := <-r.Frames():
		if f.SourceID != tapMic || f.EpisodeID != s.ID || f.StartBootNanos != tapStart || f.EpisodeNanos != 10_000_000 ||
			f.BootID != "boot" || f.ByteSize != 4 || f.SampleRate != 48000 || f.Channels != 1 || f.Dropped != 0 || f.PCM[0] != 1 {
			t.Fatalf("wrong frame: %+v", f)
		}
	default:
		t.Fatal("missing authorized frame")
	}
	for i := 0; i < cap(r.Frames())+7; i++ {
		s.PublishRecordedAudio(tapMic, tapStart, pcm)
	}
	for len(r.Frames()) > 0 {
		<-r.Frames()
	}
	s.PublishRecordedAudio(tapMic, tapStart, pcm)
	if f := <-r.Frames(); f.Dropped != 7 {
		t.Fatalf("unreported capture gap: %d", f.Dropped)
	}
	grant.Close()
	select {
	case <-r.Done:
	default:
		t.Fatal("revoke left reader live")
	}
	s.PublishRecordedAudio(tapMic, tapStart, pcm)
	if len(r.Frames()) != 0 {
		t.Fatal("revoked reader received more audio")
	}
	if _, err := grant.Subscribe(grant.campaign, grant.revision, tapOther); err == nil {
		t.Fatal("revoked subscriber reconnected")
	}
}

func tapObservation(g *RecordingAudioGrant) ApplicationRecord {
	return ApplicationRecord{Version: 1, Type: "campaign_event", Name: "speech.transcript", ClientBootID: "boot", ClientBootNanos: tapStart,
		Target: &CampaignEventTarget{Campaign: g.campaign, Revision: g.revision, Episode: "original"},
		Value: map[string]any{"kind": "speech.transcript", "text": "synthetic example", "language": "nl", "microphone": tapMic,
			"start_unix_ms": "1800000000000", "end_unix_ms": "1800000000100"}}
}

func TestRecordingAudioEventsPrivateAndScoped(t *testing.T) {
	g, r, s := tapFixture(t)
	m := g.manager
	m.active["unrelated"] = tapEpisode(t, "unrelated", "other", g.revision, 1)
	rec := tapObservation(g)
	write := func(row ApplicationRecord) error { return g.recordAt(row, tapStart+1e9, tapWall+1000, "boot") }
	if write(rec) == nil {
		t.Fatal("accepted observation without microphone audio")
	}
	s.PublishRecordedAudio(tapMic, tapStart, make([]byte, 9600))
	if write(rec) == nil {
		t.Fatal("accepted observation for undelivered PCM")
	}
	r.Delivered(<-r.Frames())
	for _, mutate := range []func(*ApplicationRecord){
		func(v *ApplicationRecord) { v.Target = nil },
		func(v *ApplicationRecord) { v.Target.Episode = "foreign" },
		func(v *ApplicationRecord) { v.Target.Revision = strings.Repeat("b", 64) },
		func(v *ApplicationRecord) { v.Target.Campaign = "unrelated" },
		func(v *ApplicationRecord) { v.Type = "event" },
		func(v *ApplicationRecord) { v.Name = "different" },
		func(v *ApplicationRecord) { v.Attributes = map[string]any{"text": "private"} },
		func(v *ApplicationRecord) { v.Model = "model" },
		func(v *ApplicationRecord) { v.ClientBootID = "other" },
		func(v *ApplicationRecord) { v.ClientBootNanos-- },
	} {
		bad := tapObservation(g)
		mutate(&bad)
		if write(bad) == nil {
			t.Errorf("accepted invalid request %+v", bad)
		}
	}
	for key, value := range map[string]any{"text": strings.Repeat("é", 513), "language": "de", "microphone": tapOther,
		"start_unix_ms": "1700000000000", "end_unix_ms": "1800000000102", "raw": "pcm", "episode_id": "another"} {
		bad := tapObservation(g)
		bad.Value.(map[string]any)[key] = value
		if write(bad) == nil {
			t.Errorf("accepted invalid %s", key)
		}
	}
	if g.recordAt(rec, tapStart+33e9, tapWall+33000, "boot") == nil {
		t.Fatal("accepted stale event")
	}
	if g.recordAt(rec, tapStart+1e9, tapWall+5000, "boot") == nil {
		t.Fatal("accepted wrong wall clock")
	}
	unscoped := rec
	unscoped.Type = "event"
	unscoped.Target = nil
	if state, err := m.RecordApplication(appconfig.RoomTranscriptsAppID, unscoped); state != "rejected" || err == nil {
		t.Error("ordinary journal bypassed target")
	}
	if err := write(rec); err != nil {
		t.Fatal(err)
	}

	original := m.active[g.campaign]
	delete(m.active, g.campaign)
	if err := write(rec); !errors.Is(err, targetUnavailable) {
		t.Fatalf("wrong rotation retry signal: %v", err)
	}
	successor := tapEpisode(t, g.campaign, "successor", strings.Repeat("b", 64), tapStart+5e8)
	m.active[g.campaign] = successor
	if !errors.Is(write(rec), targetUnavailable) {
		t.Fatal("redirected after campaign revision changed")
	}
	successor.manifest.Trigger.CampaignRevision = g.revision
	sound := rec
	sound.Name = "sound.detected"
	sound.Value = map[string]any{"kind": sound.Name, "label": "dog_bark", "score": "0.123456", "start_unix_ms": "1800000000000", "end_unix_ms": "1800000000100", "microphone": tapMic}
	for _, score := range []string{"-1", "1.01", "0.1234567", "NaN", "1e-2"} {
		bad := sound
		v := maps.Clone(sound.Value.(map[string]any))
		v["score"] = score
		bad.Value = v
		if write(bad) == nil {
			t.Fatal("invalid confidence accepted")
		}
	}
	m.sealing = []*activeEpisode{original}
	if err := write(sound); err != nil {
		t.Fatal(err)
	}
	if successor.manifest.Sources[0].Count != 0 || original.manifest.Sources[0].Count != 2 {
		t.Fatal("did not prefer draining original")
	}
	m.sealing = nil
	if err := write(sound); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*activeEpisode{original, successor} {
		b, err := os.ReadFile(filepath.Join(a.dir, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		rows := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
		if int(a.manifest.Sources[0].Count) != len(rows) {
			t.Fatal("incorrect event count")
		}
		for _, raw := range rows {
			var row storedApplicationRecord
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if row.Target != nil || row.Type != "event" || row.AppID != appconfig.RoomTranscriptsAppID || row.Attributes != nil ||
				row.ClientBootNanos != tapStart || !row.ClientTimestampAccepted || row.EpisodeNanos != tapStart-a.manifest.RequestBootNanos ||
				row.Value.(map[string]any)["episode_id"] != "original" {
				t.Fatalf("wrong timing or scope: %+v", row)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(m.active["unrelated"].dir, "events.jsonl")); err != nil || len(b) != 0 {
		t.Fatal("unrelated journal changed")
	}
	if inbox, err := m.readDeviceEvents(); err != nil || len(inbox.Events) > 0 || len(m.preRoll) > 0 {
		t.Fatal("audio event entered global storage")
	}
	g.Close()
	if write(rec) == nil {
		t.Fatal("write succeeded after revocation")
	}
}
