package twin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReadLocalizationDiagnostics(t *testing.T) {
	s := &Server{}
	handler := s.Handler()
	s.observers["paired"] = &robotSession{diagnostics: &localizationDiagnostics{RequestID: "request-one", Headings: []headingDiagnostics{{Attempts: 2}}}}
	for _, tc := range []struct {
		serial    string
		status    int
		hasRecord bool
	}{{"", 400, false}, {"unknown", 200, false}, {"paired", 200, true}} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/robot/localization-diagnostics?serial="+tc.serial, nil))
		if w.Code != tc.status {
			t.Fatalf("%q: status %d", tc.serial, w.Code)
		}
		if w.Code != 200 {
			continue
		}
		var data *localizationDiagnostics
		if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		if (data != nil) != tc.hasRecord {
			t.Fatalf("%q: %s", tc.serial, w.Body)
		}
		if data != nil && (data.RequestID != "request-one" || len(data.Headings) != 1 || data.Headings[0].Attempts != 2) {
			t.Fatal(w.Body)
		}
	}
}
