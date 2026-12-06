package perception

import (
	"testing"
	"time"
)

func TestTransactionClockDoesNotInventGapFromOlderQueuedEvaluation(t *testing.T) {
	s := openTest(t, DefaultLimits())
	clock := start
	s.SetClock(func() time.Time { return clock })
	target := observation("temperature", "temperature", 0, Number(20))
	trigger := observation("cooling", "running", 0, Boolean(true))
	rule := Expectation{ID: "cooling", Trigger: trigger.Channel, When: Boolean(true), Target: target.Channel, Direction: "decrease", MinDelta: 1, WithinMS: 8000}
	if err := s.SetExpectation(rule); err != nil {
		t.Fatal(err)
	}
	ingest(t, s, target)
	ingest(t, s, trigger)
	for n := 1; n <= 9; n++ {
		clock = start.Add(time.Duration(n)*time.Second + time.Millisecond)
		trigger = observation("cooling", "running", n, Boolean(true))
		if _, err := s.Ingest(trigger, clock.Add(-2*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(2 * time.Millisecond)
		target = observation("temperature", "temperature", n, Number(20))
		if _, err := s.Ingest(target, clock.Add(-4*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		if err := s.Tick(clock.Add(-250 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	states, err := s.Expectations()
	if err != nil || len(states) != 1 || states[0].Status != "overdue" {
		t.Fatalf("covered window became unknown: %+v %v", states, err)
	}
	for _, entry := range timelinePage(t, s, "physical").Entries {
		if entry.StartReason == "expectation_unknown" || entry.CloseReason == "stale" {
			t.Fatalf("invented coverage gap: %+v", entry)
		}
	}
}
