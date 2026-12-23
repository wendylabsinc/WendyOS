package twin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBridgeThermalFreshness(t *testing.T) {
	var temp bridgeTemperatures
	now := time.Now()
	packet := func(tick int, motor int) []byte {
		one := fmt.Sprintf(`{"temperature":%d}`, motor)
		return []byte(fmt.Sprintf(`{"topic":"rt/lf/lowstate","data":{"tick":%d,"motor_state":[%s],"bms_state":{"bq_ntc":[28,28],"mcu_ntc":[29,29],"soc":50},"temperature_ntc1":40,"temperature_ntc2":41}}`, tick, strings.TrimSuffix(strings.Repeat(one+",", 12), ",")))
	}
	temp.ingest(bridgeLowstate, packet(1, 42), now)
	if err := temp.check(now); err != nil {
		t.Fatal(err)
	}
	temp.ingest(bridgeLowstate, packet(1, 42), now.Add(2*time.Second))
	if temp.check(now.Add(2*time.Second)) == nil {
		t.Fatal("replayed packet renewed lease")
	}
	now = now.Add(3 * time.Second)
	temp.ingest(bridgeLowstate, packet(2, 65), now)
	if temp.check(now) == nil {
		t.Fatal("permitted hot motor")
	}
	now = now.Add(time.Millisecond)
	temp.ingest(bridgeLowstate, packet(2, 42), now)
	if temp.check(now) == nil {
		t.Fatal("duplicate counter cleared a hot motor")
	}
	now = now.Add(time.Millisecond)
	temp.ingest(bridgeLowstate, []byte("{}"), now)
	if temp.check(now) == nil {
		t.Fatal("permitted incomplete temperatures")
	}
	// The paired Wi-Fi feed sends one body sensor and no robot tick.
	missingFields := strings.ReplaceAll(strings.ReplaceAll(string(packet(3, 42)), `"tick":3,`, ""), `,"temperature_ntc2":41`, "")
	now = now.Add(time.Millisecond)
	temp.ingest(bridgeLowstate, []byte(missingFields), now)
	if err := temp.check(now); err == nil || !strings.Contains(err.Error(), "second body temperature") || !strings.Contains(err.Error(), "sample counter") {
		t.Fatalf("missing sensor diagnostics: %v", err)
	}
	full := []byte(strings.Replace(string(packet(3, 42)), bridgeLowstate, bridgeFullLowstate, 1))
	temp.ingest(bridgeFullLowstate, full, now)
	now = now.Add(time.Millisecond)
	temp.ingest(bridgeLowstate, []byte(missingFields), now)
	if err := temp.check(now); err != nil {
		t.Fatalf("full stream with interleaved LF: %v", err)
	}
	temp.ingest(bridgeLowstate, packet(4, 42), now.Add(2*time.Second))
	temp.ingest(bridgeFullLowstate, full, now.Add(2*time.Second))
	if temp.check(now.Add(2*time.Second)) == nil {
		t.Fatal("stale full telemetry was refreshed")
	}
	now = now.Add(3 * time.Second)
	temp.ingest(bridgeFullLowstate, []byte(strings.Replace(string(packet(4, 70)), bridgeLowstate, bridgeFullLowstate, 1)), now)
	temp.ingest(bridgeLowstate, packet(5, 42), now)
	if err := temp.check(now); err == nil || !strings.Contains(err.Error(), "motor temperature") {
		t.Fatal("LF cleared a full-stream thermal trip")
	}
	root := t.TempDir()
	for i, kind := range []string{"CPU-therm", "GPU-therm"} {
		dir := filepath.Join(root, fmt.Sprintf("thermal_zone%d", i))
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "type"), []byte(kind), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "temp"), []byte("42000"), 0644); err != nil {
			t.Fatal(err)
		}
		if (computeThermal(root) == nil) != (i == 1) {
			t.Fatalf("invalid readiness with %d sensors", i+1)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "thermal_zone1/temp"), []byte("70000"), 0644); err != nil {
		t.Fatal(err)
	}
	if computeThermal(root) == nil {
		t.Fatal("permitted hot GPU")
	}
}
