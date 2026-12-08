package twin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

// The agent reads host sysfs on every request. Measure age from the start of
// the request so neither RPC latency nor container clock skew extends a lease.
type bridgeOrinThermal struct {
	mu                 sync.Mutex
	sampled, requested time.Time
	fault              error
}

func (g *bridgeOrinThermal) request(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requested = now
}

func (g *bridgeOrinThermal) check(now time.Time) error {
	return g.checkWith(now, "/sys/class/thermal")
}

func (g *bridgeOrinThermal) checkWith(now time.Time, root string) error {
	// Read directly whenever the service namespace exposes the sensors.
	// In particular, a hot direct reading vetoes even a recent cool agent reading.
	direct := orinTemperatures(orinSysfs(root))
	if direct != nil && !errors.Is(direct, errOrinMissing) {
		return direct
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	age := now.Sub(g.sampled)
	if !g.sampled.IsZero() && age >= 0 && age <= time.Second {
		if g.fault == nil || direct != nil || !errors.Is(g.fault, errOrinMissing) {
			return g.fault
		}
	}
	return direct
}

var errOrinMissing = errors.New("Waiting for Orin temperature readings")

func orinSysfs(root string) []*pb.ThermalZone {
	var zones []*pb.ThermalZone
	paths, _ := filepath.Glob(filepath.Join(root, "thermal_zone*"))
	for _, path := range paths {
		label, err := os.ReadFile(filepath.Join(path, "type"))
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(path, "temp"))
		if err != nil {
			continue
		}
		value, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err != nil {
			value = 0 // An available malformed sensor must fail validation.
		}
		zones = append(zones, &pb.ThermalZone{Name: strings.TrimSpace(string(label)), TempC: value / 1000})
	}
	return zones
}

func orinTemperatures(zones []*pb.ThermalZone) error {
	required := []string{"cpu-thermal", "gpu-thermal", "tj-thermal", "soc0-thermal", "soc1-thermal", "soc2-thermal"}
	seen := make(map[string]bool)
	for _, z := range zones {
		name := strings.ToLower(z.GetName())
		if !(strings.Contains(name, "cpu") || strings.Contains(name, "gpu") || strings.Contains(name, "soc") || strings.Contains(name, "tj")) {
			continue
		}
		if err := checkTemps("Orin "+name, []float64{z.GetTempC()}, 70); err != nil {
			return err
		}
		seen[name] = true
	}
	for _, name := range required {
		if !seen[name] {
			return fmt.Errorf("%w (%s).", errOrinMissing, name)
		}
	}
	return nil
}

func (g *bridgeOrinThermal) monitor(ctx context.Context, conn grpc.ClientConnInterface) {
	client := pb.NewWendyContainerServiceClient(conn)
	for ctx.Err() == nil {
		now := time.Now()
		g.mu.Lock()
		active := now.Sub(g.requested) <= 90*time.Second
		g.mu.Unlock()
		if active {
			query, cancel := context.WithTimeout(ctx, 950*time.Millisecond)
			res, err := client.GetResourceStats(query, &pb.GetResourceStatsRequest{})
			cancel()
			if err == nil {
				err = orinTemperatures(res.GetHost().GetThermalZones())
			} else {
				err = fmt.Errorf("%w from the device agent.", errOrinMissing)
			}
			g.mu.Lock()
			g.sampled, g.fault = now, err
			g.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}
