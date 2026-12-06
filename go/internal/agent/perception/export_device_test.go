package perception

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
)

func TestRetrievedDeviceTimeline(t *testing.T) {
	path := os.Getenv("WENDY_PERCEPTION_TEST_TIMELINE_EXPORT")
	if path == "" {
		t.Skip("no retrieved timeline supplied")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	latest := map[string]TimelineEntry{}
	records := 0
	for {
		stored, _, err := data.ReadRecording(f)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var entry TimelineEntry
		if err := json.Unmarshal(stored.Record.Payload, &entry); err != nil {
			t.Fatal(err)
		}
		if stored.Record.Id != fmt.Sprintf("%s-r%d", entry.ID, entry.Revision) || stored.StreamDescriptor.Schema != TimelineSchema || stored.AppId != "dev.wendy.perception" {
			t.Fatal("timeline identity/schema mismatch")
		}
		if err := entry.First.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := entry.Last.Validate(); err != nil {
			t.Fatal(err)
		}
		if entry.Revision > latest[entry.ID].Revision {
			latest[entry.ID] = entry
		}
		records++
	}
	changes := false
	for _, e := range latest {
		if e.Channel.Property == "temperature" && e.Channel.Origin == "simulated" && e.Samples == 12 && e.Changes == 2 && len(e.Examples) == 2 {
			changes = true
		}
	}
	if records < 3 || !changes {
		t.Fatal("retrieved timeline lost the verified intermediate changes")
	}
	t.Logf("verified %d checksummed snapshots and %d timeline entries from Wendy Data", records, len(latest))
}
