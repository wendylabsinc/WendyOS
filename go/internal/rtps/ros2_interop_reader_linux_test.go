//go:build linux

package rtps

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/rtps/cdr"
)

// interopTalker is a real ROS 2 node publishing Temperature messages.
type interopTalker struct {
	cmd   *exec.Cmd
	ready chan struct{}
	done  chan struct{}
}

// startInteropTalker runs the rclpy talker next to the subscriber script and
// returns once it has created its publisher.
func startInteropTalker(ctx context.Context, t *testing.T, rmw string, domain int, topic, frameID, reliability string) *interopTalker {
	t.Helper()
	script := filepath.Join(filepath.Dir(os.Getenv(interopSubscriberEnv)), "ros2_interop_talker.py")
	cmd := exec.CommandContext(ctx, "python3", script, "--topic", topic, "--frame-id", frameID, "--reliability", reliability)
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
	n := &interopTalker{cmd: cmd, ready: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(n.done)
		scanner := bufio.NewScanner(stdout)
		announced := false
		for scanner.Scan() {
			var record interopRecord
			if json.Unmarshal(scanner.Bytes(), &record) == nil && record.Ready != nil && !announced {
				announced = true
				close(n.ready)
			}
		}
		_ = cmd.Wait()
		if !announced {
			close(n.ready)
		}
	}()
	t.Cleanup(func() { n.stop(false) })
	select {
	case <-n.ready:
	case <-ctx.Done():
		t.Fatal("ROS 2 talker did not start")
	}
	return n
}

// stop ends the node: with graceful it is interrupted, as a stopped app is,
// and withdraws its endpoints; without, it is killed and says nothing.
func (n *interopTalker) stop(graceful bool) {
	if graceful {
		_ = n.cmd.Process.Signal(syscall.SIGINT)
		select {
		case <-n.done:
			return
		case <-time.After(10 * time.Second):
		}
	}
	_ = n.cmd.Process.Kill()
	<-n.done
}

// interopReader is a read-only participant on the loopback interface, as the
// agent has one for the cameras of an app on the host network.
func interopReader(ctx context.Context, t *testing.T, domain int) *Participant {
	t.Helper()
	cfg := Config{DomainID: domain, Interface: "lo"}
	if os.Getenv("WENDY_ROS2_INTEROP_VERBOSE") != "" {
		start := time.Now()
		cfg.Logf = func(format string, args ...any) {
			fmt.Fprintf(os.Stderr, "    [domain %d +%.3fs] %s\n", domain, time.Since(start).Seconds(), fmt.Sprintf(format, args...))
		}
	}
	p, err := NewParticipant(cfg)
	if err != nil {
		t.Fatal(err)
	}
	go p.Run(ctx)
	t.Cleanup(func() {
		if t.Failed() {
			data, heartbeats := p.WriterHistogram()
			t.Logf("reader saw %+v; DATA by writer %v; HEARTBEAT by writer %v", p.Stats(), data, heartbeats)
		}
	})
	return p
}

// awaitWriter waits for a writer of topic that is not in seen.
func awaitWriter(ctx context.Context, t *testing.T, p *Participant, topic string, seen map[GUID]bool) Endpoint {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		for _, ep := range p.Endpoints() {
			if ep.Topic == topic && !seen[ep.GUID] {
				return ep
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("test ended before the writer was discovered")
		case <-deadline:
			t.Fatalf("no new writer of %s was discovered", topic)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// awaitTemperatures waits for count samples from writer, for each as long as
// the agent waits for a camera's first frame, and returns the frame ID of the
// last one.
func awaitTemperatures(t *testing.T, p *Participant, writer GUID, count int) (string, error) {
	t.Helper()
	var frameID string
	for got := 0; got < count; got++ {
		// Samples from other writers must not put the deadline off.
		deadline := time.After(15 * time.Second)
		for found := false; !found; {
			select {
			case s := <-p.Samples():
				if s.Writer != writer {
					continue
				}
				d, err := cdr.NewDecoder(s.Payload)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = d.Int32()  // stamp.sec
				_, _ = d.Uint32() // stamp.nanosec
				if frameID, err = d.String(); err != nil {
					t.Fatalf("decoding the sample: %v", err)
				}
				found = true
			case <-deadline:
				return "", fmt.Errorf("%d of %d samples from %s, then none for 15 s", got, count, writer)
			}
		}
	}
	return frameID, nil
}

// A view of a camera subscribes to the app's writer and withdraws the
// subscription when the view ends. The app is then restarted while this
// participant keeps running, which is every redeploy during development. The
// new node has seen none of the earlier subscription announcements and must
// still send to the next view. A second node is read throughout, as another
// camera or the battery state is, and must keep sending while those views
// come and go. It publishes best effort, as a camera driver with sensor-data
// QoS does.
func TestROS2NodeIsReadAgainAfterItRestarts(t *testing.T) {
	if os.Getenv(interopSubscriberEnv) == "" {
		t.Skip("needs a ROS 2 install; run .github/scripts/test-rtps-publisher-ros2.sh")
	}
	const topic, steadyTopic = "/wendy_interop/restarted", "/wendy_interop/steady"
	domain := 84
	for _, rmw := range []string{"rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"} {
		for _, exit := range []string{"stopped", "killed"} {
			domain++
			domain := domain
			t.Run(rmw+"/"+exit, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				p := interopReader(ctx, t, domain)
				seen := map[GUID]bool{}
				startInteropTalker(ctx, t, rmw, domain, steadyTopic, "steady", "best_effort")
				steady := awaitWriter(ctx, t, p, "rt"+steadyTopic, seen)
				if err := p.Subscribe(steady); err != nil {
					t.Fatal(err)
				}
				for run := 1; run <= 3; run++ {
					frameID := fmt.Sprintf("run-%d", run)
					node := startInteropTalker(ctx, t, rmw, domain, topic, frameID, "reliable")
					ep := awaitWriter(ctx, t, p, "rt"+topic, seen)
					seen[ep.GUID] = true
					if err := p.Subscribe(ep); err != nil {
						t.Fatal(err)
					}
					got, err := awaitTemperatures(t, p, ep.GUID, 1)
					if err != nil {
						t.Fatalf("run %d of the node: %v", run, err)
					}
					if got != frameID {
						t.Fatalf("run %d of the node: sample has frame ID %q, want %q", run, got, frameID)
					}
					p.Unsubscribe(ep.GUID)
					// One more sample than the participant queues, so that
					// the last was sent after the view ended.
					if _, err := awaitTemperatures(t, p, steady.GUID, cap(p.Samples())+1); err != nil {
						t.Fatalf("run %d of the node: the other node stopped being read when the view ended: %v", run, err)
					}
					node.stop(exit == "stopped")
				}
			})
		}
	}
}
