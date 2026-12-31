//go:build linux

package rtps

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

// The reader interop tests start real ROS 2 nodes that publish and require
// this package's read-only participant to discover their publishers. They run
// through .github/scripts/test-rtps-publisher-ros2.sh, like the tests in
// ros2_interop_linux_test.go, and are skipped everywhere else.
const interopPublisherEnv = "WENDY_ROS2_INTEROP_PUBLISHER"

// startInteropPublisher runs the rclpy publisher and returns once its
// publishers exist. The node keeps publishing until the test ends.
func startInteropPublisher(ctx context.Context, t *testing.T, rmw string, domain int, topics []string, extraArgs ...string) func() {
	t.Helper()
	args := []string{os.Getenv(interopPublisherEnv), "--timeout", "120"}
	for _, topic := range topics {
		args = append(args, "--topic", topic)
	}
	args = append(args, extraArgs...)
	cmd := exec.CommandContext(ctx, "python3", args...)
	localhostOnly := os.Getenv("WENDY_ROS2_INTEROP_LOCALHOST_ONLY")
	if localhostOnly == "" {
		localhostOnly = "1"
	}
	cmd.Env = append(os.Environ(),
		"RMW_IMPLEMENTATION="+rmw, "ROS_DOMAIN_ID="+strconv.Itoa(domain), "ROS_LOCALHOST_ONLY="+localhostOnly)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
	}
	t.Cleanup(stop)
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		var record struct {
			Ready bool `json:"ready"`
		}
		if json.Unmarshal(scanner.Bytes(), &record) == nil && record.Ready {
			return stop
		}
	}
	t.Fatalf("ROS 2 publisher exited before its publishers existed: %v", scanner.Err())
	return nil
}

// An app usually creates its publishers as it starts, and the agent joins the
// app's graph afterwards: up to a minute later, on the next camera reconcile.
// The node does not announce those publishers again unprompted. It names them
// in a HEARTBEAT and sends them only once it has read our ACKNACK.
func TestROS2NodePublishersAreDiscoveredByALateParticipant(t *testing.T) {
	if os.Getenv(interopPublisherEnv) == "" {
		t.Skip("needs a ROS 2 install; run .github/scripts/test-rtps-publisher-ros2.sh")
	}
	topics := []string{"/wendy_interop/cam0/image", "/wendy_interop/cam1/image"}
	domain := 80
	for _, rmw := range []string{"rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"} {
		domain++
		domain := domain
		t.Run(rmw, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			startInteropPublisher(ctx, t, rmw, domain, topics)

			cfg := Config{DomainID: domain, Interface: "lo"}
			start := time.Now()
			if os.Getenv("WENDY_ROS2_INTEROP_VERBOSE") != "" {
				cfg.Logf = func(format string, args ...any) {
					fmt.Fprintf(os.Stderr, "    [domain %d +%.3fs] %s\n", domain, time.Since(start).Seconds(), fmt.Sprintf(format, args...))
				}
			}
			p, err := NewParticipant(cfg)
			if err != nil {
				t.Fatal(err)
			}
			go p.Run(ctx)

			missing := func() []string {
				found := map[string]bool{}
				for _, ep := range p.Endpoints() {
					if ep.Type == "sensor_msgs::msg::dds_::CompressedImage_" {
						found[ep.Topic] = true
					}
				}
				var out []string
				for _, topic := range topics {
					if !found["rt"+topic] {
						out = append(out, topic)
					}
				}
				return out
			}
			deadline := time.Now().Add(20 * time.Second)
			for len(missing()) != 0 && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if left := missing(); len(left) != 0 {
				data, heartbeats := p.WriterHistogram()
				t.Fatalf("publishers of %v were not discovered in %s; participant saw %+v; DATA by writer %v; HEARTBEAT by writer %v",
					left, time.Since(start).Round(time.Millisecond), p.Stats(), data, heartbeats)
			}
			t.Logf("discovered %d publishers %s after joining", len(topics), time.Since(start).Round(time.Millisecond))
		})
	}
}

// Fast DDS can advertise several interface addresses for one listener.
// Losing our first reply must not cost an announce interval in either mode.
func TestMultiInterfaceDiscoveryRetry(t *testing.T) {
	if os.Getenv(interopPublisherEnv) == "" {
		t.Skip("run .github/scripts/test-rtps-publisher-ros2.sh TestMultiInterfaceDiscoveryRetry multi-interface")
	}
	t.Run("localhost", func(t *testing.T) {
		t.Setenv("ROS_AUTOMATIC_DISCOVERY_RANGE", "LOCALHOST")
		t.Setenv("WENDY_ROS2_INTEROP_LOCALHOST_ONLY", "1")
		testMultiInterfaceDiscoveryRetry(t, false)
	})
	t.Run("subnet", func(t *testing.T) {
		t.Setenv("ROS_AUTOMATIC_DISCOVERY_RANGE", "SUBNET")
		t.Setenv("WENDY_ROS2_INTEROP_LOCALHOST_ONLY", "0")
		testMultiInterfaceDiscoveryRetry(t, true)
	})
}

func testMultiInterfaceDiscoveryRetry(t *testing.T, multicast bool) {
	const domain, topic = 83, "/wendy_interop/retry"
	p, err := NewParticipant(Config{DomainID: domain, Interface: "lo"})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	publisher, stop := context.WithTimeout(t.Context(), time.Minute)
	defer stop()
	startInteropPublisher(publisher, t, "rmw_fastrtps_cpp", domain, []string{topic})

	// Drop the first reply. Run only the receive loops, so no startup or
	// periodic announcement can rescue a missing retry.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := p.ucast
	if multicast {
		first = p.mcast
	}
	deadline, _ := ctx.Deadline()
	if err := first.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65536)
	n, src, err := first.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ucast.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	p.handleDatagram(buf[:n], src, multicast)
	if err := p.ucast.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(p.peers) != 1 || p.Stats().SPDPRepliesSent != 0 {
		t.Fatalf("expected one unanswered participant, got %v, stats=%+v", p.peers, p.Stats())
	}
	for _, locators := range p.peers {
		if len(locators) < 2 {
			t.Fatalf("expected multiple advertised interfaces, got %v", locators)
		}
	}
	go p.readLoop(ctx, p.ucast, false)
	if multicast {
		go p.readLoop(ctx, p.mcast, true)
	}
	for {
		select {
		case ep := <-p.Discovered():
			if ep.Topic == "rt"+topic {
				if err := p.Subscribe(ep); err != nil {
					t.Fatal(err)
				}
			}
		case sample := <-p.Samples():
			if p.Stats().SPDPRepliesSent != 1 || len(sample.Payload) < 256 {
				t.Fatalf("unexpected recovery: %d bytes, stats=%+v", len(sample.Payload), p.Stats())
			}
			for i, b := range sample.Payload[len(sample.Payload)-256:] {
				if b != byte(i) {
					t.Fatalf("publisher payload byte %d = %d", i, b)
				}
			}
			return
		case <-ctx.Done():
			t.Fatalf("no sample after missed reply: %+v", p.Stats())
		}
	}
}
