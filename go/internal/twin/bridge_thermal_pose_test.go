package twin

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
)

func compactTemperature(roll float64, temp int) []byte {
	motor := fmt.Sprintf(`{"temperature":%d}`, temp)
	return []byte(fmt.Sprintf(`{"topic":"rt/lf/lowstate","data":{"imu_state":{"rpy":[%f,0.2,0.9]},"motor_state":[%s],"temperature_ntc1":35,"bms_state":{"bq_ntc":[31,32],"mcu_ntc":[30,31],"soc":92}}}`, roll, strings.TrimSuffix(strings.Repeat(motor+",", 12), ",")))
}
func sportPose(roll float64, at time.Time) []byte {
	return []byte(fmt.Sprintf(`{"topic":%q,"data":{"imu_state":{"rpy":[%f,0.2,-0.1]},"stamp":{"sec":%d,"nanosec":%d}}}`, sitenav.PoseTopic, roll, at.Unix(), at.Nanosecond()))
}
func TestBridgeSingleBodyRequiresIndependentAdvancingPoses(t *testing.T) {
	start := time.Unix(100, 0)
	var guard bridgeTemperatures
	guard.singleBody = true
	feed := func(roll float64, at time.Time, lowFirst bool) {
		low := compactTemperature(roll, 32)
		pose := sportPose(roll, at)
		if lowFirst {
			guard.ingest(bridgeLowstate, low, at)
		}
		guard.ingest(sitenav.PoseTopic, pose, at)
		if !lowFirst {
			guard.ingest(bridgeLowstate, low, at)
		}
	}
	feed(.01, start, true)
	if guard.check(start) == nil {
		t.Fatal("one packet granted motion")
	}
	next := start.Add(50 * time.Millisecond)
	feed(.02, next, false)
	if err := guard.check(next); err != nil {
		t.Fatal(err)
	}
	// An old lowstate replayed with new transport times and a progressing
	// but different pose stream cannot refresh the lease.
	for i := 1; i <= 25; i++ {
		at := next.Add(time.Duration(i) * 50 * time.Millisecond)
		guard.ingest(bridgeLowstate, compactTemperature(.02, 32), at)
		guard.ingest(sitenav.PoseTopic, sportPose(.03, at), at)
	}
	now := next.Add(2 * time.Second)
	if guard.check(now) == nil {
		t.Fatal("unmatched or repeated sensor data renewed readiness")
	}
	guard.ingest(bridgeLowstate, compactTemperature(.1, 22), now)
	guard.ingest(sitenav.PoseTopic, sportPose(.1, next), now)
	if guard.check(now) == nil {
		t.Fatal("stale capture renewed readiness")
	}
	feed(.11, now.Add(50*time.Millisecond), true)
	feed(.12, now.Add(100*time.Millisecond), true)
	if err := guard.check(now.Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	at := now.Add(101 * time.Millisecond)
	guard.ingest(bridgeLowstate, compactTemperature(.8, 66), at)
	if err := guard.check(at); err == nil || !strings.Contains(err.Error(), "motor temperature") {
		t.Fatalf("hot sample missed: %v", err)
	}
	guard.ingest(sitenav.PoseTopic, sportPose(.8, at), at)
	if guard.check(at) == nil {
		t.Fatal("pose cleared hot sample")
	}
}

func TestCompactLatestTemperatureIsIndependentOfSportAttitude(t *testing.T) {
	start := time.Unix(100, 0)
	var guard = bridgeTemperatures{singleBody: true}
	for i, sample := range []struct{ low, pose float64 }{
		{-.039377, -.039359}, {-.039359, -.039385}, {-.039277, -.039269},
	} {
		at := start.Add(time.Duration(i) * 50 * time.Millisecond)
		guard.ingest(bridgeLowstate, compactTemperature(sample.low, 33), at)
		guard.ingest(sitenav.PoseTopic, sportPose(sample.pose, at), at.Add(25*time.Millisecond))
		if got := guard.check(at.Add(30 * time.Millisecond)); (got == nil) != (i > 0) {
			t.Fatalf("sample %d: unexpected result: %v", i, got)
		}
	}
	// An unrelated fresh motion receipt never renews temperature telemetry.
	last := start.Add(100 * time.Millisecond)
	for i := 1; i <= 20; i++ {
		at := last.Add(time.Duration(i) * 50 * time.Millisecond)
		guard.ingest(sitenav.PoseTopic, sportPose(.08+float64(i)/1000, at), at)
		guard.ingest(bridgeLowstate, compactTemperature(-.039277, 33), at)
	}
	if err := guard.check(last.Add(time.Second + time.Nanosecond)); err == nil || !strings.Contains(err.Error(), "temperatures") {
		t.Fatalf("frozen telemetry extended its receipt: %v", err)
	}
}

func TestCompactLatestDoesNotHideHeatOrMissingMotion(t *testing.T) {
	zero := time.Unix(100, 0)
	guard := bridgeTemperatures{singleBody: true}
	for i := 0; i < 20; i++ {
		at := zero.Add(time.Duration(i) * 50 * time.Millisecond)
		guard.ingest(bridgeLowstate, compactTemperature(.01*float64(i), 31), at)
		// A replayed motion capture must not authorize steps.
		guard.ingest(sitenav.PoseTopic, sportPose(.12, zero), at)
		if guard.check(at) == nil {
			t.Fatal("one motion capture accepted")
		}
	}
	for i := 20; i < 23; i++ {
		at := zero.Add(time.Duration(i) * 50 * time.Millisecond)
		guard.ingest(sitenav.PoseTopic, sportPose(.12, at), at)
	}
	now := zero.Add(1100 * time.Millisecond)
	if err := guard.check(now); err != nil {
		t.Fatalf("fresh independent readings rejected: %v", err)
	}
	guard.ingest(bridgeLowstate, compactTemperature(.19, 65), now)
	guard.ingest(bridgeLowstate, compactTemperature(.18, 31), now.Add(-time.Millisecond))
	guard.ingest(sitenav.PoseTopic, sportPose(.19, now), now)
	if err := guard.check(now); err == nil || !strings.Contains(err.Error(), "motor temperature") {
		t.Fatalf("earlier cool packet or pose cleared the latest heat fault: %v", err)
	}
	guard.ingest(bridgeLowstate, []byte("{}"), now.Add(time.Millisecond))
	if guard.check(now.Add(time.Millisecond)) == nil {
		t.Fatal("missing telemetry permitted a gesture")
	}
}
