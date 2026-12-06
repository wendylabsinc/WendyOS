package perception

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type testRecorder struct {
	fail    bool
	records []Observation
}

func (r *testRecorder) Record(_ context.Context, o Observation) (RecordingReceipt, error) {
	if r.fail {
		return RecordingReceipt{}, errors.New("journal full")
	}
	r.records = append(r.records, o)
	return RecordingReceipt{RecordID: o.ID, State: "COMMITTED"}, nil
}

func TestAPIRequiresRecordingBeforeCurrentState(t *testing.T) {
	s := openTest(t, DefaultLimits())
	recorder := &testRecorder{fail: true}
	api := &API{Store: s, Recorder: recorder, Now: func() time.Time { return start }}
	handler := api.Handler()
	o := observation("sensor", "temperature", 0, Number(20))
	body, _ := json.Marshal(o)
	call := func() int {
		r := httptest.NewRequest("POST", "/v1/observations", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if code := call(); code != http.StatusServiceUnavailable {
		t.Fatalf("journal failure status %d", code)
	}
	rows, _ := s.States(Query{Limit: 10}, start)
	if len(rows) != 0 {
		t.Fatal("unrecorded observation entered current state")
	}
	recorder.fail = false
	if code := call(); code != http.StatusOK {
		t.Fatalf("commit status %d", code)
	}
	rows, _ = s.States(Query{Limit: 10}, start)
	if len(rows) != 1 || len(recorder.records) != 1 {
		t.Fatal("committed observation missing")
	}
}

func TestAPIRejectsUnauthenticatedMalformedAndOversizedInput(t *testing.T) {
	s := openTest(t, DefaultLimits())
	recorder := &testRecorder{}
	handler := (&API{Store: s, Recorder: recorder, Token: "test-token", Now: func() time.Time { return start }}).Handler()
	o := observation("sensor", "temperature", 0, Number(20))
	good, _ := json.Marshal(o)
	for _, tc := range []struct {
		name, token string
		body        []byte
		want        int
	}{
		{"missing auth", "", good, http.StatusUnauthorized},
		{"wrong auth", "wrong", good, http.StatusUnauthorized},
		{"two objects", "test-token", append(append([]byte{}, good...), good...), http.StatusBadRequest},
		{"unknown field", "test-token", []byte(`{"unexpected":true}`), http.StatusBadRequest},
		{"oversized", "test-token", bytes.Repeat([]byte(" "), 40000), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/v1/observations", bytes.NewReader(tc.body))
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
		})
	}
	if len(recorder.records) != 0 {
		t.Fatal("invalid request reached Wendy Data")
	}
}
