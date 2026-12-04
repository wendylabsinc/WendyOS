package services

import (
	"context"
	"encoding/json"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats"
	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats/rosbattery"
	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
)

const go2LowStateTopic = "rt/lf/lowstate"

// Battery reports a fresh reading only when the connected robot is unambiguous.
func (s *UnitreeService) Battery() *hoststats.Battery {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var connected *unitreeSession
	for _, session := range s.sessions {
		if session.link == nil || !session.link.Connected() {
			continue
		}
		if connected != nil {
			return nil
		}
		connected = session
	}
	if connected == nil || connected.battery == nil || time.Since(connected.batteryAt) > rosbattery.StaleAfter {
		return nil
	}
	b := *connected.battery
	return &b
}

// monitorBattery runs for the lifetime of one validated connection.
func (s *UnitreeService) monitorBattery(ctx context.Context, session *unitreeSession, link unitreeLink) {
	var messages <-chan unitree.TopicMessage
	if stream, ok := link.(unitreeStreamLink); ok {
		for {
			ch, _, cancel, err := stream.Subscribe([]string{go2LowStateTopic}, false)
			if err == nil {
				messages = ch
				defer cancel()
				break
			}
			select {
			case <-ctx.Done():
				return
			case <-link.Done():
				return
			case <-time.After(unitreeRetryDelay(s.retry)):
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-link.Done():
			return
		case msg, ok := <-messages:
			if !ok {
				return
			}
			if msg.Binary || msg.Topic != go2LowStateTopic {
				continue
			}
			if battery := decodeGo2Battery(msg.Data); battery != nil {
				s.mu.Lock()
				session.battery, session.batteryAt = battery, msg.Received
				s.mu.Unlock()
			}
		}
	}
}

func decodeGo2Battery(envelope []byte) *hoststats.Battery {
	var msg struct {
		Data struct {
			BMS struct {
				SOC     *uint8 `json:"soc"`
				Current int32  `json:"current"`
			} `json:"bms_state"`
		} `json:"data"`
	}
	if json.Unmarshal(envelope, &msg) != nil || msg.Data.BMS.SOC == nil {
		return nil
	}
	b, _ := rosbattery.Go2Battery(*msg.Data.BMS.SOC, msg.Data.BMS.Current)
	return b
}
