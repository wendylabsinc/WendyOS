package appconfig

import (
	"encoding/json"
	"testing"
)

// Agents released before externalPort and containerPort decode ports with
// plain json tags "host" and "container". A config sent by this CLI must
// still give them the right ports.
func TestPortMappingJSONKeepsOlderAgentsWorking(t *testing.T) {
	sent := PortMapping{Host: 18080, Container: 8080, Protocol: "udp"}
	data, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var older struct {
		Host      uint16 `json:"host"`
		Container uint16 `json:"container"`
		Protocol  string `json:"protocol,omitempty"`
	}
	if err := json.Unmarshal(data, &older); err != nil || older.Host != 18080 || older.Container != 8080 || older.Protocol != "udp" {
		t.Fatalf("older agent decoded %s as %+v (err %v)", data, older, err)
	}
	var current PortMapping
	if err := json.Unmarshal(data, &current); err != nil || current.Host != sent.Host || current.Container != sent.Container || current.Protocol != sent.Protocol {
		t.Fatalf("round trip of %s gave %+v (err %v)", data, current, err)
	}
	exposed := PortMapping{Host: 18080, Container: 8080, Expose: []string{"host"}, BindAddress: "0.0.0.0"}
	data, _ = json.Marshal(exposed)
	current = PortMapping{}
	if err := json.Unmarshal(data, &current); err != nil || current.BindAddress != "0.0.0.0" || len(current.Expose) != 1 {
		t.Fatalf("round trip of %s gave %+v (err %v)", data, current, err)
	}
}
