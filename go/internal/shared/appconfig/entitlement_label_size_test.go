package appconfig

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Entitlements are stored as container labels, which containerd caps at
// 4096 bytes for key and value together. A manifest that cannot be stored
// must fail validation, not the deploy.
func TestValidateRejectsEntitlementTooLargeToStore(t *testing.T) {
	manifest := func(rules int) []byte {
		browse := make([]map[string]any, rules)
		for i := range browse {
			browse[i] = map[string]any{"service": fmt.Sprintf("_svc%02dabcdefghij._tcp", i), "sources": []string{"wendy-net", "cloud", "host"}}
		}
		data, _ := json.Marshal(map[string]any{
			"appId": "com.example.rules", "platform": "linux", "version": "1.0.0",
			"entitlements": []map[string]any{{"type": "network", "mode": "virtual", "browse": browse}},
		})
		return data
	}
	if cfg, err := LoadFromBytes(manifest(5)); err != nil || cfg.Validate() != nil {
		t.Fatalf("5 rules: load %v, validate %v", err, cfg.Validate())
	}
	cfg, err := LoadFromBytes(manifest(60))
	if err == nil {
		err = cfg.Validate()
	}
	if err == nil || !strings.Contains(err.Error(), "at most 4096") {
		t.Fatalf("60 rules: err = %v, want a size error", err)
	}
}

// A stored label is within containerd's limit by construction. Reading it
// back must not drop the policy because re-encoding it would be larger, as
// it is for labels written with only the older port keys.
func TestParseKeepsStoredPolicyThatReencodesLarger(t *testing.T) {
	key := EntitlementAnnotationKeyPrefix + EntitlementNetwork
	// Enough ports that re-encoding them grows the value by more than one
	// rule, so the largest stored value below the limit always re-encodes over it.
	var mapped []string
	for port := 18080; port < 18090; port++ {
		mapped = append(mapped, fmt.Sprintf(`{"host":%d,"container":%d,"expose":["host"]}`, port, port-10000))
	}
	ports := strings.Join(mapped, ",")
	value := ""
	for rules := 1; ; rules++ {
		browse := make([]string, rules)
		for i := range browse {
			browse[i] = fmt.Sprintf(`{"service":"_svc%02dabcdefghij._tcp","sources":["wendy-net","cloud","host"]}`, i)
		}
		next := `{"type":"network","mode":"virtual","ports":[` + ports + `],"browse":[` + strings.Join(browse, ",") + `]}`
		if len(key)+len(next) > MaxStoredEntitlementBytes {
			break
		}
		value = next
	}
	stored := ParseEntitlementAnnotation(EntitlementNetwork, value)
	if len(stored.Browse) == 0 || len(stored.Ports) != 10 {
		t.Fatalf("a stored %d-byte policy was dropped on read: %+v", len(key)+len(value), stored)
	}
	if reencoded := EntitlementAnnotationValue(stored); len(key)+len(reencoded) <= MaxStoredEntitlementBytes {
		t.Fatalf("test precondition: re-encoding should exceed the limit, got %d bytes", len(key)+len(reencoded))
	}
}
