package perception

import (
	"path/filepath"
	"testing"
	"time"
)

func timelinePage(t *testing.T, s *Store, origin string) TimelinePage {
	t.Helper()
	page, err := s.Timeline(TimelineQuery{Origin: origin, From: start.Add(-time.Hour), Until: start.Add(3 * time.Hour), Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestTimelineRetainsChangesAndQuietSamplesBeyondRawHistory(t *testing.T) {
	s := openTest(t, Limits{Channels: 10, History: 3, Attention: 10})
	for i := 0; i < 20; i++ {
		value := 20.
		if i >= 5 && i < 10 {
			value = 22
		}
		ingest(t, s, observation("sensor", "temperature", i, Number(value)))
	}
	page := timelinePage(t, s, "physical")
	if len(page.Entries) != 1 {
		t.Fatalf("steady channel fragmented: %+v", page)
	}
	e := page.Entries[0]
	if e.Samples != 20 || e.Changes != 2 || len(e.Examples) != 2 || *e.Min != 20 || *e.Max != 22 || *e.First.Value.Number != 20 || *e.Last.Value.Number != 20 {
		t.Fatalf("lost intermediate change: %+v", e)
	}
	if err := s.Tick(start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	e, err := s.TimelineEntry(e.ID)
	if err != nil || !e.Closed || e.CloseReason != "stale" || !e.Last.At.Equal(start.Add(19*time.Second)) {
		t.Fatalf("source expiry refreshed the sample: %+v %v", e, err)
	}
}

func TestTimelineSeparatesGapsAndSyntheticInputs(t *testing.T) {
	s := openTest(t, DefaultLimits())
	ingest(t, s, observation("sensor", "temperature", 0, Number(20)))
	ingest(t, s, observation("sensor", "temperature", 10, Number(20)))
	replay := observation("sensor", "temperature", 11, Number(99))
	replay.Origin = "replayed"
	ingest(t, s, replay)
	physical := timelinePage(t, s, "")
	if len(physical.Entries) != 2 || physical.Entries[1].StartReason != "coverage_gap" {
		t.Fatalf("gap concealed: %+v", physical)
	}
	if got := timelinePage(t, s, "replayed"); len(got.Entries) != 1 || *got.Entries[0].Last.Value.Number != 99 {
		t.Fatalf("replay mixed into physical history: %+v", got)
	}
}

func TestTimelineDurabilityPaginationAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	s, err := Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	config := DefaultMemoryConfig()
	config.MaxEntries = 10
	config.SegmentMS = 1000
	if err := s.ConfigureMemory(config); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 15; i++ {
		ingest(t, s, observation("sensor", "temperature", i, Number(float64(i))))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ConfigureMemory(config); err != nil {
		t.Fatal(err)
	}
	query := TimelineQuery{From: start, Until: start.Add(time.Hour), Limit: 3}
	seen := map[string]bool{}
	for {
		page, err := s.Timeline(query)
		if err != nil {
			t.Fatal(err)
		}
		if page.Evicted != 5 {
			t.Fatalf("eviction not disclosed: %+v", page)
		}
		for _, entry := range page.Entries {
			if seen[entry.ID] {
				t.Fatal("pagination repeated an entry")
			}
			seen[entry.ID] = true
		}
		if !page.More {
			break
		}
		if page.Next == "" {
			t.Fatal("missing pagination cursor")
		}
		query.After = page.Next
	}
	if len(seen) != 10 {
		t.Fatalf("lost retained history: %d", len(seen))
	}
	if err := s.Tick(start.Add(31 * 24 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if page := timelinePage(t, s, ""); len(page.Entries) != 0 || page.Evicted != 15 {
		t.Fatalf("expired memory remained: %+v", page)
	}
}

func TestTimelineKeepsLateInputWithoutReplacingCurrentState(t *testing.T) {
	s := openTest(t, DefaultLimits())
	ingest(t, s, observation("sensor", "temperature", 10, Number(25)))
	o := observation("sensor", "temperature", 2, Number(19))
	if _, err := s.Ingest(o, start.Add(11*time.Second)); err != nil {
		t.Fatal(err)
	}
	page := timelinePage(t, s, "")
	if len(page.Entries) != 2 || page.Entries[0].StartReason != "late_observation" {
		t.Fatalf("late input lost its acquisition time: %+v", page)
	}
	states, err := s.States(Query{Limit: 10}, start.Add(11*time.Second))
	if err != nil || *states[0].Observation.Value.Number != 25 {
		t.Fatal("late timeline input replaced the present")
	}
}
