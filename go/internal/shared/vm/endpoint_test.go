package vm

import "testing"

func TestMatchAgentEndpoint(t *testing.T) {
	statuses := func() ([]Status, error) {
		return []Status{{Name: "active", Running: true, State: State{NetMode: NetUser, AgentPort: 52099}}}, nil
	}
	for _, tt := range []struct {
		name, addr string
		tunnel     bool
		want       string
		fail       bool
	}{
		{"", "127.0.0.1:52099", false, "active", false},
		{"active", "127.0.0.1:52100", false, "active", false},
		{"", "127.0.0.1:52099", true, "", false},
		{"", "192.0.2.5:52099", false, "", false},
		{"replaced", "127.0.0.1:52099", false, "", true},
		{"active", "127.0.0.1:52098", false, "", true},
		{"active", "192.0.2.5:52099", false, "", true},
	} {
		got, err := MatchAgentEndpoint(tt.name, tt.addr, tt.tunnel, statuses)
		if got != tt.want || (err != nil) != tt.fail {
			t.Errorf("endpoint %+v matched %q, error %v", tt, got, err)
		}
	}
}
