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
