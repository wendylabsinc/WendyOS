package services

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
)

// Synthetic 20 Hz readings with realistic stationary Air noise.
func go2PostureSample(at time.Time) unitree.TopicMessage {
	raw := fmt.Sprintf(`{"type":"msg","topic":"rt/lf/sportmodestate","data":{
		"stamp":{"sec":%d,"nanosec":%d},"mode":0,"body_height":0.320334,
		"position":[1,2,0.307],"velocity":[0.0073,0.0017,-0.0199],"yaw_speed":-0.002131,
		"imu_state":{"rpy":[-0.039,0.041,0.21],"gyroscope":[0.007,-0.004,-0.002]}}}`, at.Unix(), at.Nanosecond())
	return unitree.TopicMessage{Topic: go2PostureTopic, Data: []byte(raw), Received: at}
}

func go2PostureWarm(end time.Time) go2PostureWindow {
	var w go2PostureWindow
	for i := 10; i >= 0; i-- {
		w.observe(go2PostureSample(end.Add(-time.Duration(i) * 50 * time.Millisecond)))
	}
	return w
}

func TestGo2PostureFrameMetadata(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var empty go2PostureWindow
	if got := empty.at(now); got != (go2FramePosture{}) {
		t.Fatal("camera without telemetry reported a posture", got)
	}
	w := go2PostureWarm(now)
	got := w.at(now.Add(20 * time.Millisecond))
	payload, err := json.Marshal(got)
	if err != nil || string(payload) != `{"go2_standing_still":true,"go2_height_m":0.320334,"go2_pitch_rad":0.041,"go2_roll_rad":-0.039}` {
		t.Fatal(string(payload), err)
	}
	for _, frame := range []time.Time{now.Add(-time.Millisecond), now.Add(201 * time.Millisecond), {}} {
		payload, err := json.Marshal(w.at(frame))
		if err != nil || string(payload) != `{"go2_standing_still":false}` {
			t.Fatal("invalid frame inherited posture", frame, string(payload), err)
		}
	}
	w.observe(unitree.TopicMessage{Topic: "rt/lf/lowstate"})
	if !w.at(now).StandingStill {
		t.Fatal("unrelated telemetry reset the posture window")
	}
	next := go2PostureSample(now.Add(50 * time.Millisecond))
	next.Data = []byte(strings.Replace(string(next.Data), `"mode":0`, `"mode":1`, 1))
	w.observe(next)
	if !w.at(next.Received).StandingStill {
		t.Fatal("stationary evidence lost across equivalent standing modes")
	}
	next.Binary = true
	w.observe(next)
	if got := w.at(next.Received); got != (go2FramePosture{}) {
		t.Fatal("binary posture packet should clear prior measurements", got)
	}
}

func TestGo2PostureRequiresContinuousStanding(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, test := range []struct{ name, from, to string }{
		{"walking", "0.0073", "0.15"},
		{"rising", "-0.0199", "0.26"},
		{"turning", "-0.002131", "0.3"},
		{"shaking", "-0.004", "0.12"},
		{"low", "0.320334", "0.14"},
		{"inconsistent height", "0.307", "0.16"},
		{"tilted", "-0.039", "-0.25"},
		{"position jump", "[1,2,", "[1.2,2,"},
		{"yaw jump", "0.21", "1.21"},
		{"unknown velocity", "0.0073", "null"},
		{"missing yaw speed", "yaw_speed", "unavailable"},
		{"missing height", "0.320334", "null"},
		{"missing timestamp", "stamp", "unavailable"},
		{"incomplete gyro", "0.007,-0.004,", ""},
		{"missing pitch", "0.041", "null"},
		{"invalid nanoseconds", `"nanosec":0`, `"nanosec":1000000000`},
		{"wrong envelope", "sportmodestate", "lowstate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := go2PostureWarm(now.Add(-50 * time.Millisecond))
			m := go2PostureSample(now)
			m.Data = []byte(strings.Replace(string(m.Data), test.from, test.to, 1))
			w.observe(m)
			if w.at(now).StandingStill {
				t.Fatal("unsafe posture used for projection")
			}
			for i := 1; i <= 11; i++ {
				at := now.Add(time.Duration(i) * 50 * time.Millisecond)
				w.observe(go2PostureSample(at))
				if w.at(at).StandingStill != (i == 11) {
					t.Fatal("unexpected recovery at sample", i)
				}
			}
		})
	}
}

func TestGo2PostureRequiresDistinctFreshReadings(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, test := range []struct {
		name             string
		capture, receipt time.Duration
	}{
		{"duplicate capture", 0, 50 * time.Millisecond},
		{"reversed capture", -time.Millisecond, 50 * time.Millisecond},
		{"duplicate receipt", 20 * time.Millisecond, 0},
		{"missing samples", 210 * time.Millisecond, 210 * time.Millisecond},
		{"late delivery", 50 * time.Millisecond, time.Second},
		{"future capture", 130 * time.Millisecond, 50 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := go2PostureWarm(now)
			m := go2PostureSample(now.Add(test.capture))
			m.Received = now.Add(test.receipt)
			w.observe(m)
			if w.at(m.Received).StandingStill {
				t.Fatal("expired or repeated reading counted")
			}
		})
	}
	var burst go2PostureWindow
	for i := 0; i <= 10; i++ {
		m := go2PostureSample(now.Add(time.Duration(i-10) * 50 * time.Millisecond))
		m.Received = now.Add(time.Duration(i) * time.Millisecond)
		burst.observe(m)
	}
	if burst.at(now.Add(12 * time.Millisecond)).StandingStill {
		t.Fatal("buffered burst counted as sustained live observations")
	}
}
