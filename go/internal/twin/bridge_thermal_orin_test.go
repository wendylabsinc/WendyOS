package twin

import (
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBridgeOrinThermalSources(t *testing.T) {
	names := []string{"cpu-thermal", "gpu-thermal", "tj-thermal", "soc0-thermal", "soc1-thermal", "soc2-thermal"}
	var zones []*pb.ThermalZone
	for _, name := range names {
		zones = append(zones, &pb.ThermalZone{Name: name, TempC: 45})
	}
	if orinTemperatures(zones) != nil || orinTemperatures(zones[1:]) == nil {
		t.Fatal("expected every gateway sensor")
	}
	now := time.Now()
	g := bridgeOrinThermal{sampled: now}
	root := t.TempDir()
	if g.checkWith(now, root) != nil || g.checkWith(now.Add(time.Second+1), root) == nil {
		t.Fatal("agent freshness")
	}
	zones[1].TempC = 70
	g.fault = orinTemperatures(zones)
	if g.checkWith(now, root) == nil {
		t.Fatal("hot gateway GPU")
	}
	g.fault = nil
	d := filepath.Join(root, "thermal_zone0")
	if err := os.Mkdir(d, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "type"), []byte("cpu-thermal"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "temp"), []byte("70000"), 0644); err != nil {
		t.Fatal(err)
	}
	if g.checkWith(now, root) == nil {
		t.Fatal("cool agent snapshot masked hot direct reading")
	}
}
