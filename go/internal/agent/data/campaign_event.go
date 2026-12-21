package data

import (
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"regexp"
)

// CampaignEventTarget binds a private observation to one active capture.
// A distinct record type makes older agents reject it instead of treating
// an unknown selector on a normal event as permission to broadcast.
type CampaignEventTarget struct {
	Campaign string `json:"campaign"`
	Revision string `json:"campaign_revision"`
	Episode  string `json:"episode_id"`
}

const twinAppID = "dev.wendy.digital-twin"
const twinRoomObservation = "wendy.robot-site-pose.v1"

var campaignEventDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
var campaignRobotID = regexp.MustCompile(`^go2-[a-f0-9]{24}$`)

// Only the twin's fixed, non-media observation schema is allowed. In
// particular, no opaque attributes, raw serials, packets or command data.
func validRoomObservation(value any) bool {
	v, ok := value.(map[string]any)
	if !ok {
		return false
	}
	id, _ := v["robot_id"].(string)
	digest, _ := v["room_sha256"].(string)
	online, ok := v["online"].(bool)
	if !ok || v["robot"] != "go2" || !campaignRobotID.MatchString(id) ||
		!campaignEventDigest.MatchString(digest) || v["scan_key"] != digest[:16] {
		return false
	}
	fields := 6 // robot, robot_id, online, room_sha256, scan_key, status
	if battery, exists := v["battery_percent"]; exists {
		n, number := battery.(float64)
		age, measured := v["battery_age_s"].(float64)
		if !online || !number || !measured || n != math.Trunc(n) || n < 0 || n > 100 || age < 0 || age >= 40 {
			return false
		}
		fields += 2
	}
	switch v["status"] {
	case "placed":
		position, point := v["position"].(map[string]any)
		angle, heading := v["heading_deg"].(float64)
		age, measured := v["age_s"].(float64)
		if !online || !point || len(position) != 3 || !heading || math.Abs(angle) > 180 || !measured || age < 0 || age >= 5 {
			return false
		}
		for _, axis := range []string{"x", "y", "z"} {
			if n, ok := position[axis].(float64); !ok || math.Abs(n) >= 10000 {
				return false
			}
		}
		fields += 3
	case "lost", "unavailable":
	default:
		return false
	}
	return len(v) == fields
}

// This path has no device-wide event inbox, inference triggers, pre-roll,
// draining episode or durable journal. Recheck the target under the same
// lock as the append so a rotation cannot redirect the observation.
func (m *Manager) recordCampaignEvent(row storedApplicationRecord) (string, error) {
	t := row.Target
	if row.AppID != twinAppID || row.Version != 1 || row.Type != "campaign_event" ||
		row.Name != twinRoomObservation || t == nil || t.Campaign == "" || !campaignEventDigest.MatchString(t.Revision) ||
		t.Episode == "" || row.Model != "" || row.Attributes != nil || len(row.Inputs) != 0 ||
		row.ClientBootID != "" || row.ClientBootNanos != 0 || !validRoomObservation(row.Value) {
		return "rejected", errors.New("invalid targeted room observation")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.active[t.Campaign]
	if a == nil || !a.capturesApplications || a.manifest.ID != t.Episode ||
		a.manifest.Trigger.CampaignName != t.Campaign || a.manifest.Trigger.CampaignRevision != t.Revision ||
		row.AgentReceiptBootNanos < a.manifest.RequestBootNanos {
		return "rejected", errors.New("target campaign episode unavailable")
	}
	row.Target, row.Type, row.ClientBootID = nil, "event", a.manifest.BootID
	row.EpisodeNanos = row.AgentReceiptBootNanos - a.manifest.RequestBootNanos
	b, err := json.Marshal(row)
	if err != nil {
		return "rejected", err
	}
	if err := appendJSONL(filepath.Join(a.dir, "events.jsonl"), b); err != nil {
		return "rejected", err
	}
	for i := range a.manifest.Sources {
		if a.manifest.Sources[i].Source.ID == "applications" {
			a.manifest.Sources[i].Count++
		}
	}
	return "recorded", nil
}
