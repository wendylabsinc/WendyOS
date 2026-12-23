//go:build linux

package rtps

import (
	"context"
	"os"
	"testing"
	"time"
)

// A camera app can restart while the agent's shared participant stays alive.
// A new publisher must receive the current subscriptions even though it never
// saw the announcements and withdrawals sent to the previous app instance.
func TestROS2NodeImagesResumeAfterPublisherRestart(t *testing.T) {
	if os.Getenv(interopPublisherEnv) == "" {
		t.Skip("needs a ROS 2 install; run .github/scripts/test-rtps-publisher-ros2.sh")
	}
	topics := []string{"/wendy_interop/restart/cam0", "/wendy_interop/restart/cam1", "/wendy_interop/restart/cam2"}
	for i, rmw := range []string{"rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"} {
		t.Run(rmw, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
			defer cancel()
			domain := 91 + i
			cfg := Config{DomainID: domain, Interface: "lo"}
			if os.Getenv("WENDY_ROS2_INTEROP_VERBOSE") != "" {
				cfg.Logf = t.Logf
			}
			p, err := NewParticipant(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			go p.Run(ctx)
			previous := map[GUID]bool{}
			for generation := 0; generation < 3; generation++ {
				stop := startInteropPublisher(ctx, t, rmw, domain, topics, "--image")
				endpoints := map[string]Endpoint{}
				// The first SPDP reply can precede ROS initialization. Allow its
				// normal periodic retry; the image-delivery deadline below stays short.
				deadline := time.Now().Add(announceInterval + 5*time.Second)
				for len(endpoints) < len(topics) && time.Now().Before(deadline) {
					for _, ep := range p.Endpoints() {
						for _, topic := range topics {
							if ep.Topic == "rt"+topic && !previous[ep.GUID] && ep.Type == "sensor_msgs::msg::dds_::Image_" {
								endpoints[topic] = ep
							}
						}
					}
					if len(endpoints) < len(topics) {
						time.Sleep(20 * time.Millisecond)
					}
				}
				if len(endpoints) != len(topics) {
					t.Fatalf("generation %d: discovered %d/%d publishers; stats=%+v endpoints=%+v", generation, len(endpoints), len(topics), p.Stats(), p.Endpoints())
				}
				received := map[GUID]int{}
				for _, topic := range topics {
					ep := endpoints[topic]
					if err := p.Subscribe(ep); err != nil {
						t.Fatal(err)
					}
					received[ep.GUID] = 0
				}
				timer := time.NewTimer(8 * time.Second)
				complete := func() bool {
					for _, n := range received {
						if n < 3 {
							return false
						}
					}
					return true
				}
				for !complete() {
					select {
					case sample := <-p.Samples():
						if _, ok := received[sample.Writer]; ok {
							if len(sample.Payload) < 32*24*3 {
								t.Fatalf("truncated RGB image: %d bytes", len(sample.Payload))
							}
							received[sample.Writer]++
						}
					case <-timer.C:
						t.Fatalf("generation %d: pictures per current writer %v; subscriptions never recovered", generation, received)
					}
				}
				timer.Stop()
				t.Logf("generation %d: received images from all %d publishers", generation, len(received))
				for _, ep := range endpoints {
					p.Unsubscribe(ep.GUID)
					previous[ep.GUID] = true
				}
				stop()
			}
		})
	}
}
