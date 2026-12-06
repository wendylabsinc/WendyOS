package perception

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEvidenceRejectsUnknownOversizedAndWrongMedia(t *testing.T) {
	s := openTest(t, DefaultLimits())
	h := (&API{Store: s, Now: func() time.Time { return start }, EvidenceStreams: map[string]WendyRecorder{"frames": {Socket: "/missing"}, "audio": {Socket: "/missing"}}}).Handler()
	for _, tc := range []struct {
		kind, content string
		data          []byte
		want          int
	}{
		{"unknown", "image/jpeg", []byte("x"), http.StatusServiceUnavailable},
		{"frames", "image/jpeg", bytes.Repeat([]byte("x"), 170<<10), http.StatusRequestEntityTooLarge},
		{"frames", "image/jpeg", []byte("x"), http.StatusBadRequest},
		{"audio", "audio/wav", []byte("RIFFtiny"), http.StatusBadRequest},
		{"frames", "text/plain", []byte{0xff, 0xd8, 0, 0xff, 0xd9}, http.StatusBadRequest},
		// A failed durable write must never return retained=true.
		{"frames", "image/jpeg", []byte{0xff, 0xd8, 0, 0xff, 0xd9}, http.StatusServiceUnavailable},
	} {
		r := httptest.NewRequest("POST", "/v1/evidence/"+tc.kind, bytes.NewReader(tc.data))
		r.Header.Set("Content-Type", tc.content)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s: %d %s", tc.kind, w.Code, w.Body.String())
		}
		if bytes.Contains(w.Body.Bytes(), []byte(`"retained":true`)) {
			t.Fatal("failed evidence reported retained")
		}
	}
}
