package data

import (
	"encoding/json"
	"strings"
	"testing"
)

const recipient = "11111111-2222-4333-8444-555555555555"

func TestCampaignNotificationRecipients(t *testing.T) {
	base := string(peopleCampaign(t))
	raw := strings.Replace(base, "  on: event", "  user_ids: ["+recipient+"]\n  on: event", 1)
	c, e := ParseCampaign([]byte(raw))
	if e != nil {
		t.Fatal(e)
	}
	if len(c.Notify.UserIDs) != 1 || c.Notify.UserIDs[0] != recipient {
		t.Fatalf("recipients lost: %+v", c.Notify)
	}
	old, e := ParseCampaign([]byte(base))
	if e != nil {
		t.Fatal(e)
	}
	if c.Revision == old.Revision {
		t.Fatal("recipient change must change revision")
	}
	b, _ := json.Marshal(c)
	var restored Campaign
	if e = json.Unmarshal(b, &restored); e != nil {
		t.Fatal(e)
	}
	if restored.Notify.UserIDs[0] != recipient {
		t.Fatal("JSON roundtrip lost recipient")
	}
	for _, value := range []string{"[bad]", "[00000000-0000-0000-0000-000000000000]", "[" + recipient + ", " + recipient + "]", "not-a-list"} {
		raw = strings.Replace(base, "  on: event", "  user_ids: "+value+"\n  on: event", 1)
		if _, e = ParseCampaign([]byte(raw)); e == nil {
			t.Fatalf("accepted invalid users: %s", value)
		}
	}
	for _, raw := range []string{strings.Replace(string(peopleCampaign(t)), "  on: event", "  user_ids: ["+recipient+"]\n  webhook: https://example.com/hook\n  on: event", 1), strings.Replace(string(peopleCampaign(t)), "  on: event", "  user_ids: ["+recipient+"]\n  on: episode_committed", 1)} {
		if _, e = ParseCampaign([]byte(raw)); e == nil {
			t.Fatal("accepted recipients for non-Cloud delivery")
		}
	}
}
