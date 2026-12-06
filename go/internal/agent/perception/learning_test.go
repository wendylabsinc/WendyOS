package perception

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLearningRequiresDurableFeedbackAndSupportsUndo(t *testing.T) {
	s := openTest(t, DefaultLimits())
	a := observation("thermometer", "temperature", 0, Number(20))
	b := observation("thermometer", "temperature", 1, Number(22))
	a.Unit, b.Unit = "Cel", "Cel"
	ingest(t, s, a)
	ingest(t, s, b)
	recorder := &testRecorder{fail: true}
	h := (&API{Store: s, Recorder: recorder, Now: func() time.Time { return start.Add(time.Hour) }}).Handler()
	request := LearningRequest{ID: "operator-1", At: start.Add(time.Minute), Channel: a.Channel, Unit: "Cel", Action: "normal", ObservationIDs: []string{a.ID, b.ID}}
	call := func(request LearningRequest, want int) Baseline {
		t.Helper()
		raw, _ := json.Marshal(request)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/learning", bytes.NewReader(raw)))
		if w.Code != want {
			t.Fatalf("got %d, want %d: %s", w.Code, want, w.Body)
		}
		var result Baseline
		if want == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
	call(request, http.StatusServiceUnavailable)
	recorder.fail = false
	result := call(request, http.StatusOK)
	if result.Count != 2 || result.Mean != 21 || result.M2 != 2 || result.Revision != 1 {
		t.Fatalf("bad learned baseline %+v", result)
	}
	if retry := call(request, http.StatusOK); retry != result {
		t.Fatalf("retry trained twice: %+v", retry)
	}
	conflict := request
	conflict.ObservationIDs = []string{b.ID}
	call(conflict, http.StatusConflict)
	duplicate := request
	duplicate.ID, duplicate.ExpectedRevision = "operator-2", 1
	call(duplicate, http.StatusConflict)
	undo := request
	undo.ID, undo.Action, undo.ExpectedRevision, undo.ObservationIDs = "operator-undo", "undo", 1, nil
	reset := call(undo, http.StatusOK)
	if reset.Count != 0 || reset.Revision != 2 {
		t.Fatalf("undo did not restore baseline: %+v", reset)
	}
	duplicate.ExpectedRevision = 2
	if again := call(duplicate, http.StatusOK); again.Count != 2 || again.Revision != 3 {
		t.Fatalf("undo did not release labels: %+v", again)
	}
	call(request, http.StatusConflict) // An old approval cannot overwrite later learning.
	if len(recorder.records) < 3 || recorder.records[0].Origin != "authored" || recorder.records[0].Property != "baseline_learning_request" {
		t.Fatal("feedback is not retained as an explicit intent")
	}
}

func TestLearningRejectsMixedOrUncertainMeasurementsAtomically(t *testing.T) {
	for _, mutation := range []struct {
		name   string
		change func(*Observation)
	}{
		{"unit", func(o *Observation) { o.Unit = "K" }},
		{"context", func(o *Observation) { o.Context = "cooling" }},
		{"unknown clock", func(o *Observation) { o.ClockErrorMS = nil }},
		{"uncertain", func(o *Observation) { o.Uncertain = true }},
		{"unavailable", func(o *Observation) { o.Quality = "unavailable" }},
		{"other origin", func(o *Observation) { o.Origin = "replayed" }},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			s := openTest(t, DefaultLimits())
			a := observation("sensor", "temperature", 0, Number(20))
			b := observation("sensor", "temperature", 1, Number(23))
			mutation.change(&b)
			ingest(t, s, a)
			ingest(t, s, b)
			recorder := &testRecorder{}
			h := (&API{Store: s, Recorder: recorder, Now: func() time.Time { return start.Add(time.Hour) }}).Handler()
			r := LearningRequest{ID: "feedback", At: start, Channel: a.Channel, Action: "normal", ObservationIDs: []string{a.ID, b.ID}}
			raw, _ := json.Marshal(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/learning", bytes.NewReader(raw)))
			if w.Code != http.StatusConflict || len(recorder.records) != 0 {
				t.Fatalf("invalid feedback was applied: %d %s", w.Code, w.Body)
			}
			r.ObservationIDs = []string{a.ID}
			raw, _ = json.Marshal(r)
			w = httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/learning", bytes.NewReader(raw)))
			if w.Code != http.StatusOK {
				t.Fatalf("failed batch partly trained sample: %s", w.Body)
			}
		})
	}
}
