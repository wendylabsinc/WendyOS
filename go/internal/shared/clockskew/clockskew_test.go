package clockskew

import (
	"strings"
	"testing"
	"time"
)

func TestWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, c := range []struct {
		name       string
		start, end time.Time
		ok         bool
	}{
		{"other clock 30s ahead", now.Add(30 * time.Second), now.Add(90 * time.Second), true},
		{"other clock 90s ahead", now.Add(90 * time.Second), now.Add(150 * time.Second), false},
		{"expired 30s ago by this clock", now.Add(-90 * time.Second), now.Add(-30 * time.Second), true},
		{"expired 90s ago by this clock", now.Add(-150 * time.Second), now.Add(-90 * time.Second), false},
	} {
		err := Window("grant", c.start, c.end, now)
		if c.ok != (err == nil) {
			t.Errorf("%s: got %v", c.name, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "clock") || !strings.Contains(err.Error(), now.UTC().Format(time.RFC3339))) {
			t.Errorf("%s: refusal does not name the clock and both times: %v", c.name, err)
		}
	}
}
