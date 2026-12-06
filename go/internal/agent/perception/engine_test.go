package perception

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func observation(source, property string, n int, value Value) Observation {
	clockError := 0.0
	return Observation{Version: 1, ID: fmt.Sprintf("%s-%s-%d", source, property, n), Channel: Channel{Source: source, Entity: "living-room", Property: property, Origin: "measured"}, Value: value, At: start.Add(time.Duration(n) * time.Second), ClockDomain: "UTC/local-boottime", ClockErrorMS: &clockError, Epoch: "boot-1", Sequence: uint64(n + 1), ValidForMS: 2000, Quality: "good"}
}

func openTest(t *testing.T, limits Limits) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "state.db"), limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func ingest(t *testing.T, s *Store, o Observation) Result {
	t.Helper()
	r, err := s.Ingest(o, o.At)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStableIntervalsDoNotHideSlowDriftOrMissingCoverage(t *testing.T) {
	s := openTest(t, DefaultLimits())
	first := observation("thermometer", "temperature", 0, Number(20))
	p := defaultPolicy(first.Channel)
	p.Tolerance = 0.2
	if err := s.SetPolicy(p); err != nil {
		t.Fatal(err)
	}
	ingest(t, s, first)
	r := ingest(t, s, observation("thermometer", "temperature", 1, Number(20.1)))
	if r.State.StableSamples != 2 || !r.State.StableSince.Equal(start) {
		t.Fatalf("lost stable interval: %+v", r.State)
	}
	r = ingest(t, s, observation("thermometer", "temperature", 2, Number(20.3)))
	if r.State.Changes != 1 || r.State.StableSamples != 1 {
		t.Fatalf("slow drift became stable: %+v", r.State)
	}
	r = ingest(t, s, observation("thermometer", "temperature", 8, Number(20.3)))
	if r.State.StableSamples != 1 || !r.State.LastGapAt.Equal(start.Add(8*time.Second)) {
		t.Fatalf("missing samples extended stability: %+v", r.State)
	}
	rows, err := s.States(Query{Limit: 10}, start.Add(11*time.Second))
	if err != nil || len(rows) != 1 || rows[0].Status != "stale" {
		t.Fatalf("stale state: %+v %v", rows, err)
	}
}

func TestDurabilityDeduplicationAndLateResults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	o := observation("camera", "occupied", 2, Boolean(true))
	ingest(t, s, o)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r := ingest(t, s, o); r.Disposition != "duplicate" {
		t.Fatalf("retry: %+v", r)
	}
	changed := o
	changed.Value = Boolean(false)
	if _, err := s.Ingest(changed, o.At); !errors.Is(err, ErrConflict) {
		t.Fatalf("ID conflict accepted: %v", err)
	}
	older := observation("camera", "occupied", 1, Boolean(false))
	r, err := s.Ingest(older, o.At)
	if err != nil || r.Disposition != "historical" {
		t.Fatalf("late result: %+v %v", r, err)
	}
	rows, _ := s.States(Query{Limit: 10}, o.At)
	if !*rows[0].Observation.Value.Bool {
		t.Fatal("late empty frame cleared current occupancy")
	}
	rows, _ = s.States(Query{Limit: 10}, start.Add(time.Hour))
	if rows[0].Status != "stale" {
		t.Fatal("restart refreshed an old observation")
	}
}

func TestEpochClockUnitAndQualityBreakContinuity(t *testing.T) {
	for _, mutation := range []struct {
		name   string
		change func(*Observation)
	}{
		{"epoch", func(o *Observation) { o.Epoch = "boot-2"; o.Sequence = 1 }},
		{"clock", func(o *Observation) { o.ClockDomain = "different-clock" }},
		{"unit", func(o *Observation) { o.Unit = "K" }},
		{"degraded", func(o *Observation) { o.Quality = "degraded" }},
		{"offline", func(o *Observation) { o.Quality = "unavailable" }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			s := openTest(t, DefaultLimits())
			ingest(t, s, observation("sensor", "temperature", 0, Number(20)))
			o := observation("sensor", "temperature", 1, Number(20))
			mutation.change(&o)
			r := ingest(t, s, o)
			if r.State.StableSamples > 1 || r.State.LastGapAt.IsZero() {
				t.Fatalf("unobserved continuity: %+v", r.State)
			}
		})
	}
}

func TestUncertainHypothesisCannotSatisfyPhysicalExpectation(t *testing.T) {
	s := openTest(t, DefaultLimits())
	target := observation("sensor", "temperature", 0, Number(25))
	trigger := observation("hvac", "cooling", 0, Boolean(true))
	ingest(t, s, target)
	ingest(t, s, trigger)
	rule := Expectation{ID: "cooling", Trigger: trigger.Channel, When: Boolean(true), Target: target.Channel, Direction: "decrease", MinDelta: 1, WithinMS: 2000}
	if err := s.SetExpectation(rule); err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(start); err != nil {
		t.Fatal(err)
	}
	hypothesis := observation("sensor", "temperature", 1, Number(20))
	hypothesis.Uncertain = true
	result := ingest(t, s, hypothesis)
	if result.State.Fresh(hypothesis.At) || result.State.Status != "uncertain" {
		t.Fatal("hypothesis became an observed physical state")
	}
	states, err := s.Expectations()
	if err != nil || len(states) != 1 || states[0].Status != "unknown" {
		t.Fatalf("uncertain cooling result %+v %v", states, err)
	}
}

func TestClockUncertaintyAndInvalidNumbers(t *testing.T) {
	s := openTest(t, DefaultLimits())
	o := observation("sensor", "temperature", 0, Number(20))
	o.ClockErrorMS = nil
	if r := ingest(t, s, o); r.State.Fresh(start) {
		t.Fatal("unknown acquisition clock treated as fresh")
	}
	for i, v := range []float64{math.NaN(), math.Inf(1), math.MaxFloat64} {
		o := observation("sensor", "temperature", i+1, Number(v))
		if _, err := s.Ingest(o, o.At); err == nil {
			t.Fatal("invalid number accepted")
		}
	}
}

func TestSourcesAndSyntheticOriginsStaySeparate(t *testing.T) {
	s := openTest(t, DefaultLimits())
	for _, origin := range []string{"measured", "replayed", "simulated"} {
		for _, source := range []string{"camera-a", "camera-b"} {
			o := observation(source, "occupied", 0, Boolean(source == "camera-a"))
			o.Origin = origin
			ingest(t, s, o)
		}
	}
	rows, err := s.States(Query{Limit: 10, Origin: "measured"}, start)
	if err != nil || len(rows) != 2 {
		t.Fatalf("mixed origins: %+v %v", rows, err)
	}
}

func TestLearningRequiresAcceptedNormalSamples(t *testing.T) {
	s := openTest(t, DefaultLimits())
	for i := 0; i < 30; i++ {
		o := observation("power", "watts", i, Number(100+float64(i%2)))
		o.LearnNormal = true
		ingest(t, s, o)
	}
	for i := 30; i < 100; i++ {
		r := ingest(t, s, observation("power", "watts", i, Number(200)))
		if !r.State.Anomaly {
			t.Fatal("persistent fault trained itself into normal")
		}
	}
	o := observation("power", "watts", 100, Number(200))
	o.Context = "cooling"
	if r := ingest(t, s, o); r.State.Anomaly {
		t.Fatal("different operating context inherited baseline")
	}
}

func TestAttentionLeasesCoalesceAndRecover(t *testing.T) {
	s := openTest(t, DefaultLimits())
	o := observation("camera", "occupied", 0, Boolean(false))
	ingest(t, s, o)
	job, err := s.ClaimAttention(start, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if second, _ := s.ClaimAttention(start, time.Minute); second != nil {
		t.Fatal("leased work claimed twice")
	}
	ingest(t, s, observation("camera", "occupied", 1, Boolean(true)))
	if err := s.CompleteAttention(o.Channel, job.Lease, start.Add(time.Second)); err == nil {
		t.Fatal("old result acknowledged new state")
	}
	newJob, _ := s.ClaimAttention(start.Add(time.Second), time.Second)
	if newJob == nil || newJob.ObservationID == job.ObservationID {
		t.Fatal("latest observation not selected")
	}
	retry, _ := s.ClaimAttention(start.Add(3*time.Second), time.Second)
	if retry == nil || retry.Lease == newJob.Lease {
		t.Fatal("expired worker not reclaimed")
	}
	if err := s.CompleteAttention(o.Channel, retry.Lease, start.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.Tick(start.Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	check, _ := s.ClaimAttention(start.Add(4*time.Second), time.Second)
	if check == nil || check.Reason != "source_check" {
		t.Fatalf("expired source not checked: %+v", check)
	}
}

func TestQuietScenesStillGetSemanticChecks(t *testing.T) {
	s := openTest(t, DefaultLimits())
	o := observation("camera", "occupied", 0, Boolean(false))
	p := defaultPolicy(o.Channel)
	p.CheckEveryMS = 1000
	if err := s.SetPolicy(p); err != nil {
		t.Fatal(err)
	}
	ingest(t, s, o)
	job, _ := s.ClaimAttention(start, time.Second)
	if err := s.CompleteAttention(o.Channel, job.Lease, start); err != nil {
		t.Fatal(err)
	}
	ingest(t, s, observation("camera", "occupied", 1, Boolean(false)))
	if err := s.Tick(start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	job, _ = s.ClaimAttention(start.Add(time.Second), time.Second)
	if job == nil || job.Reason != "periodic_check" {
		t.Fatalf("quiet scene was ignored: %+v", job)
	}
}

func TestExpectationSeparatesFailureFromMissingEvidence(t *testing.T) {
	for _, scenario := range []string{"overdue", "satisfied", "outage", "reboot"} {
		t.Run(scenario, func(t *testing.T) {
			s := openTest(t, DefaultLimits())
			trigger := observation("hvac", "cooling", 0, Boolean(true))
			target := observation("thermometer", "temperature", 0, Number(25))
			rule := Expectation{ID: "cooling-response", Trigger: trigger.Channel, When: Boolean(true), Target: target.Channel, Direction: "decrease", MinDelta: 1, WithinMS: 5000, AllowedLatenessMS: 500}
			if err := s.SetExpectation(rule); err != nil {
				t.Fatal(err)
			}
			ingest(t, s, target)
			ingest(t, s, trigger)
			for i := 1; i <= 5; i++ {
				ingest(t, s, observation("hvac", "cooling", i, Boolean(true)))
				if scenario == "outage" && i >= 2 {
					continue
				}
				value := 25.0
				if scenario == "satisfied" && i == 5 {
					value = 23
				}
				o := observation("thermometer", "temperature", i, Number(value))
				if scenario == "reboot" && i >= 3 {
					o.Epoch = "boot-2"
				}
				ingest(t, s, o)
			}
			if err := s.Tick(start.Add(5500 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			rows, err := s.Expectations()
			want := scenario
			if scenario == "outage" || scenario == "reboot" {
				want = "unknown"
			}
			if err != nil || len(rows) != 1 || rows[0].Status != want {
				t.Fatalf("expectation: %+v, want %s, error %v", rows, want, err)
			}
		})
	}
}

func TestCapacityRetentionAndConcurrentReaders(t *testing.T) {
	s := openTest(t, Limits{Channels: 2, History: 8, Attention: 1})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			_, _ = s.States(Query{Limit: 10}, start.Add(time.Duration(i)*time.Second))
		}
	}()
	for i := 0; i < 40; i++ {
		ingest(t, s, observation("sensor", "temperature", i, Number(float64(i))))
	}
	wg.Wait()
	events, err := s.Events(0, 100)
	if err != nil || len(events) > 8 {
		t.Fatalf("unbounded events: %d %v", len(events), err)
	}
	ingest(t, s, observation("sensor-b", "temperature", 40, Number(20)))
	o := observation("sensor-c", "temperature", 40, Number(20))
	if _, err := s.Ingest(o, o.At); !errors.Is(err, ErrCapacity) {
		t.Fatalf("capacity: %v", err)
	}
}
