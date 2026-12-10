package perception

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMediaHealthExpiresWithoutInventingReadiness(t *testing.T) {
	now := start
	h := (&API{Now: func() time.Time { return now }}).Handler()
	call := func(method, body string) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, "/v1/media", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("health failed: %s", w.Body)
		}
		return w.Body.String()
	}
	if !strings.Contains(call("GET", ""), "not_reporting") {
		t.Fatal("missing worker became ready")
	}
	call("POST", `{"epoch":"boot-1","state":"running","statistics":{"video_samples":7}}`)
	if !strings.Contains(call("GET", ""), `"running"`) {
		t.Fatal("live worker not reported")
	}
	now = now.Add(31 * time.Second)
	if !strings.Contains(call("GET", ""), `"stale"`) {
		t.Fatal("dead worker remained ready")
	}
}
