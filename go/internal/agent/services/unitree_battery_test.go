package services

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats"
	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats/rosbattery"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
)

func TestDecodeGo2Battery(t *testing.T) {
	for _, tc := range []struct {
		bms  string
		want *hoststats.Battery
	}{
		{`{"soc":87,"current":-900}`, &hoststats.Battery{Percent: 87, State: hoststats.BatteryDischarging}},
		{`{"soc":100,"current":700}`, &hoststats.Battery{Percent: 100, State: hoststats.BatteryCharging}},
		{`{"soc":0}`, &hoststats.Battery{State: hoststats.BatteryUnknown}},
		{`{}`, nil}, {`{"soc":null}`, nil}, {`{"soc":101}`, nil}, {`{"soc":-1}`, nil}, {`!`, nil},
	} {
		got := decodeGo2Battery([]byte(`{"data":{"bms_state":` + tc.bms + `}}`))
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", tc.bms, got, tc.want)
		}
	}
}

func TestUnitreeBatterySession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testUnitreeService(t)
		next := &teleopFixtureLink{testUnitreeLink: newTestUnitreeLink(), messages: make(chan unitree.TopicMessage, 1)}
		s.dial = func(context.Context, string, string, string) (unitreeLink, error) { return next, nil }
		p := unitree.Pairing{Device: unitree.Device{Serial: "GO2TEST1"}}
		first := &teleopFixtureLink{testUnitreeLink: newTestUnitreeLink(), messages: make(chan unitree.TopicMessage, 1)}
		s.replaceSession(p, first)
		synctest.Wait()
		if !slices.Equal(first.telemetrySub.topics, []string{go2LowStateTopic}) {
			t.Fatalf("subscribed to %v", first.telemetrySub.topics)
		}
		send := func(link *teleopFixtureLink) {
			link.messages <- unitree.TopicMessage{Topic: go2LowStateTopic, Received: time.Now(),
				Data: []byte(`{"type":"msg","topic":"rt/lf/lowstate","data":{"bms_state":{"soc":64}}}`)}
			synctest.Wait()
		}
		check := func(wantBattery bool) {
			t.Helper()
			got := batteryToProto(s.Battery())
			if (got != nil) != wantBattery || (got != nil && (got.Percent != 64 || got.SecondsRemaining != nil)) {
				t.Fatalf("battery = %v, want present = %v", got, wantBattery)
			}
		}
		check(false)
		send(first)
		check(true)
		time.Sleep(rosbattery.StaleAfter + time.Second)
		check(false)
		send(first)
		s.replaceSession(unitree.Pairing{Device: unitree.Device{Serial: "GO2TEST2"}}, newTestUnitreeLink())
		check(false)
		s.stopSession("GO2TEST2")
		check(true)
		first.Close()
		synctest.Wait()
		check(false)
		time.Sleep(2 * s.retry)
		synctest.Wait()
		check(false)
		send(next)
		check(true)
		s.stopSession(p.Device.Serial)
		check(false)
		if !first.telemetrySub.cancelled || !next.telemetrySub.cancelled {
			t.Fatal("battery subscription outlived its session")
		}
	})
}
