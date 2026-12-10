package twin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twincapture"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

const (
	bridgeLowstate     = "rt/lf/lowstate"
	bridgeFullLowstate = "rt/lowstate"
)

type bridgeTemperatures struct {
	mu         sync.Mutex
	stamp      time.Time
	tick       uint32
	haveTick   bool
	fullStream bool
	singleBody bool
	pairs      bridgeThermalPairs
	lastLow    time.Time
	haveBody2  bool
	fault      string
}

func checkTemps(group string, values []float64, limit float64) error {
	if len(values) == 0 {
		return fmt.Errorf("Missing %s temperatures.", group)
	}
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v >= 150 {
			return fmt.Errorf("Invalid %s temperature.", group)
		}
		if v >= limit {
			return fmt.Errorf("%s temperature %.1f°C exceeds the %.0f°C motion limit.", group, v, limit)
		}
	}
	return nil
}

func (t *bridgeTemperatures) ingest(topic string, raw []byte, stamp time.Time) {
	var m struct {
		Topic string
		Data  struct {
			IMU     struct{ RPY []float64 } `json:"imu_state"`
			Tick    *uint32
			Motors  []struct{ Temperature float64 } `json:"motor_state"`
			Battery struct {
				BQ  []float64 `json:"bq_ntc"`
				MCU []float64 `json:"mcu_ntc"`
				SOC *float64  `json:"soc"`
			} `json:"bms_state"`
			Body1 *float64 `json:"temperature_ntc1"`
			Body2 *float64 `json:"temperature_ntc2"`
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if topic == sitenav.PoseTopic {
		if t.singleBody && !t.fullStream && !t.haveTick {
			t.pairs.observePose(raw, stamp)
			t.confirmThermalPair()
		}
		return
	}
	if topic != bridgeLowstate && topic != bridgeFullLowstate {
		return
	}
	// Both subscriptions belong to this paired serial. Once its full stream
	// starts, only that stream can renew readiness until the next connection.
	if topic == bridgeFullLowstate && !t.fullStream {
		t.fullStream = true
		t.pairs = bridgeThermalPairs{}
		t.lastLow = time.Time{}
		t.haveTick = false
		t.stamp = time.Time{}
	} else if t.fullStream && topic == bridgeLowstate {
		return
	}
	if !stamp.After(t.lastLow) {
		return
	}
	t.lastLow = stamp
	t.pairs.pending = bridgeAttitude{}
	if json.Unmarshal(raw, &m) != nil || m.Topic != topic {
		t.fault = "Go2 sent unreadable temperature telemetry."
		return
	}
	var missing []string
	if len(m.Data.Motors) < 12 {
		missing = append(missing, "leg motor temperatures")
	}
	if len(m.Data.Battery.BQ) == 0 || len(m.Data.Battery.MCU) == 0 {
		missing = append(missing, "battery temperatures")
	}
	if m.Data.Body1 == nil {
		missing = append(missing, "first body temperature")
	}
	compact := t.singleBody && topic == bridgeLowstate
	if m.Data.Body2 != nil {
		t.haveBody2 = true
	}
	if m.Data.Body2 == nil && (!compact || t.haveBody2) {
		missing = append(missing, "second body temperature")
	}
	if m.Data.Tick == nil && (!compact || t.haveTick) {
		missing = append(missing, "sample counter")
	}
	advancing := false
	if m.Data.Tick != nil {
		tick := *m.Data.Tick
		advancing = !t.haveTick || int32(tick-t.tick) > 0
		if advancing {
			t.tick, t.haveTick = tick, true
		}
	}
	if len(missing) != 0 {
		t.fault = "Go2 motion needs the missing telemetry: " + strings.Join(missing, ", ") + "."
		return
	}
	body := []float64{*m.Data.Body1}
	if m.Data.Body2 != nil {
		body = append(body, *m.Data.Body2)
	}
	motors := make([]float64, 12)
	for i := range motors {
		motors[i] = m.Data.Motors[i].Temperature
	}
	for _, err := range []error{checkTemps("motor", motors, 65), checkTemps("battery", append(m.Data.Battery.BQ, m.Data.Battery.MCU...), 45), checkTemps("body", body, 60)} {
		if err != nil {
			t.fault = err.Error()
			return
		}
	}
	if soc := m.Data.Battery.SOC; soc == nil || *soc < 20 || *soc > 100 {
		t.fault = "Go2 battery charge is below 20% or unavailable."
		return
	}
	if m.Data.Tick != nil {
		if !advancing {
			return
		}
		t.stamp = stamp
		t.fault = ""
		return
	}
	angles, ok := bridgeAngles(m.Data.IMU.RPY)
	if !ok {
		t.fault = "Waiting for Go2 orientation in the temperature packet."
		return
	}
	t.pairs.pending = bridgeAttitude{angles: angles, received: stamp}
	t.confirmThermalPair()
}

func (t *bridgeTemperatures) confirmThermalPair() {
	if stamp := t.pairs.matchedStamp(); !stamp.IsZero() && stamp.After(t.stamp) {
		t.stamp = stamp
		t.fault = ""
	}
}

func (t *bridgeTemperatures) check(now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fault != "" {
		return errors.New(t.fault)
	}
	if age := now.Sub(t.stamp); age < 0 || age > time.Second {
		return errors.New("Waiting for fresh Go2 motor, battery and body temperatures.")
	}
	return nil
}

func computeThermal(root string) error {
	zones, _ := filepath.Glob(filepath.Join(root, "thermal_zone*"))
	cpu, gpu := false, false
	for _, zone := range zones {
		b, _ := os.ReadFile(filepath.Join(zone, "type"))
		name := strings.ToLower(string(b))
		c, g := strings.Contains(name, "cpu"), strings.Contains(name, "gpu")
		if !(c || g || strings.Contains(name, "soc") || strings.Contains(name, "tj")) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(zone, "temp"))
		if err != nil {
			return errors.New("Gateway temperature sensor unavailable.")
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil {
			return errors.New("Invalid gateway temperature.")
		}
		if err = checkTemps("gateway", []float64{v / 1000}, 70); err != nil {
			return err
		}
		cpu, gpu = cpu || c, gpu || g
	}
	if !cpu || !gpu {
		return errors.New("Waiting for gateway CPU and GPU temperatures.")
	}
	return nil
}

func (t *bridgeTemperatures) monitor(ctx context.Context, conn grpc.ClientConnInterface, serial string, capture *twincapture.Recorder) {
	client := pb.NewWendyUnitreeRobotServiceClient(conn)
	for ctx.Err() == nil {
		topics := []string{bridgeLowstate, bridgeFullLowstate}
		if t.singleBody {
			topics = append(topics, sitenav.PoseTopic)
		}
		stream, err := client.Stream(ctx, &pb.UnitreeStreamRequest{Serial: serial, Topics: topics})
		for err == nil {
			var msg *pb.UnitreeStreamMessage
			msg, err = stream.Recv()
			if err == nil {
				packet := msg.GetTopic()
				capture.Topic(serial, packet)
				if packet != nil && !packet.Binary {
					t.ingest(packet.Topic, packet.Data, time.Unix(0, packet.ReceivedUnixNanos))
				}
			}
		}
		t.mu.Lock()
		t.stamp = time.Time{}
		t.haveTick = false
		t.fullStream = false
		t.pairs = bridgeThermalPairs{}
		t.lastLow = time.Time{}
		t.haveBody2 = false
		t.fault = "Waiting for the paired Go2 lowstate stream."
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "not connected") {
			t.fault = "Go2 is disconnected from the gateway. Reconnect Go2 in Wendy Desktop."
		}
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}
