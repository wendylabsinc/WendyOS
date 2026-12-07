//go:build linux

package ros2sensor_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/mcusource"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink/sim"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"go.uber.org/zap"
)

// These tests run the whole path with the real pieces: a simulated SensorLink
// board that offers only a temperature channel, the agent's supervisor and
// bridge, and a ROS 2 node subscribed with rclpy. They need a ROS 2 install,
// so they run through `swift-e2e-testing ros2-interop` and are skipped
// elsewhere. Swift owns the acceptance assertions over observations emitted
// by these fixtures.

type tcpDialer struct{}

func (tcpDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// noCameras is the camera loopback of a device whose paired source has no
// camera: nothing is ever mounted.
type noCameras struct{}

func (noCameras) EnsureNode(context.Context, uint32, string) error { return nil }
func (noCameras) NodePath(uint32) (string, bool)                   { return "", false }
func (noCameras) RemoveCamera(uint32)                              {}

func celsius(v float32) []byte {
	return binary.LittleEndian.AppendUint32(nil, math.Float32bits(v))
}

// TestROS2NodeReceivesAPairedTemperatureSensor has the ROS 2 app on the
// host's network, as an app with the host network entitlement is.
func TestROS2NodeReceivesAPairedTemperatureSensor(t *testing.T) {
	subscriber := os.Getenv("WENDY_ROS2_INTEROP_SUBSCRIBER")
	if subscriber == "" {
		t.Skip("needs a ROS 2 install; run `swift-e2e-testing ros2-interop`")
	}
	for i, rmw := range []string{"rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"} {
		t.Run(rmw, func(t *testing.T) { pairedSensorReachesROS2Node(t, subscriber, rmw, 90+i, false) })
	}
}

// TestIsolatedROS2AppReceivesAPairedTemperatureSensor has the ROS 2 app in a
// network namespace of its own, as an app is by default, so the agent has to
// enter that namespace to publish. That takes CAP_SYS_ADMIN; the Swift runner
// gives this pass the required container capabilities.
func TestIsolatedROS2AppReceivesAPairedTemperatureSensor(t *testing.T) {
	subscriber := os.Getenv("WENDY_ROS2_INTEROP_SUBSCRIBER")
	if subscriber == "" || os.Getenv("WENDY_ROS2_INTEROP_NETNS") == "" {
		t.Skip("needs a ROS 2 install and the right to enter network namespaces; run `swift-e2e-testing ros2-interop`")
	}
	for i, rmw := range []string{"rmw_cyclonedds_cpp", "rmw_fastrtps_cpp"} {
		t.Run(rmw, func(t *testing.T) { pairedSensorReachesROS2Node(t, subscriber, rmw, 95+i, true) })
	}
}

func pairedSensorReachesROS2Node(t *testing.T, subscriber, rmw string, domain int, isolated bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	boardUncertaintyUs := uint32(150)
	// The board: one generic sensor channel, no camera, no microphone.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go sim.Serve(ctx, ln, sim.Options{
		Manifest: &sensorlinkpb.SensorManifest{Sensors: []*sensorlinkpb.SensorDescriptor{{
			ChannelId: 3, Name: "chip-temperature",
			Format: &sensorlinkpb.SensorDescriptor_Sensor{Sensor: &sensorlinkpb.SensorFormat{
				Schema: "wendy.temperature.celsius.f32le.v1", SampleBytes: 4, RateHz: 50}},
		}}},
		Frames:        [][]byte{celsius(20.5), celsius(21), celsius(21.5)},
		FrameInterval: 20 * time.Millisecond,
		// Like a board, it stamps its readings with a clock of its own: it has
		// been up five seconds and reads its sensor every 20 ms, exactly.
		TsUs: func(seq uint32) uint64 { return 5_000_000 + uint64(seq)*20_000 },
		// And it says how well it knows them: it read its clock 300 us apart
		// around each reading.
		TsUncertaintyUs: &boardUncertaintyUs,
	})

	// The agent. Its only running ROS 2 app is the node started below: on the
	// host's network like this process, or in a network of its own, which the
	// agent learns of once the app is up.
	var appPID atomic.Uint32
	if !isolated {
		appPID.Store(uint32(os.Getpid()))
	}
	pool := rtps.NewPool()
	defer pool.Close()
	apps := func(context.Context) ([]ros2camera.Graph, error) {
		pid := appPID.Load()
		if pid == 0 {
			return nil, nil
		}
		return []ros2camera.Graph{{Key: "app", InstanceKey: "app", DomainID: domain,
			NetworkNamespacePID: pid, HostNetwork: !isolated, SensorRead: true}}, nil
	}
	bridge := ros2sensor.New(zap.NewNop(), pool, apps)
	go bridge.Run(ctx)
	supervisor := mcusource.NewSupervisor(zap.NewNop(), noCameras{},
		func(_ mcusource.SensorPairing, addr string) (mcusource.SensorTransport, error) {
			return mcusource.NewTCPTransport(tcpDialer{}, addr), nil
		},
		func(string) ros2camera.CameraWriter { return nil }, nil)
	supervisor.SetGenericSink(bridge)
	pairing := mcusource.SensorPairing{SourceAssetID: 7, OrgID: 1, Name: "porch-board"}
	go func() { _ = supervisor.RunPairing(ctx, pairing, ln.Addr().String()) }()

	// The app: an ordinary ROS 2 node with a default (reliable) subscription.
	const count = 12
	const topic = "/sensorlink/porch_board/chip_temperature"
	args := []string{subscriber,
		"--topic", topic, "--type", "temperature", "--timing-topic", topic + "/timing",
		"--reliability", "reliable", "--count", strconv.Itoa(count), "--timeout", "60"}
	cmd := exec.CommandContext(ctx, "python3", args...)
	if isolated {
		// A new network namespace starts with its loopback down.
		cmd = exec.CommandContext(ctx, "unshare", append([]string{"--net", "python3"}, append(args, "--bring-up-loopback")...)...)
	}
	// Loopback only unless the script asks for the wider discovery an app
	// with ROS 2 scope "network" has; the agent publishes on loopback either
	// way.
	localhostOnly := os.Getenv("WENDY_ROS2_INTEROP_LOCALHOST_ONLY")
	if localhostOnly == "" {
		localhostOnly = "1"
	}
	cmd.Env = append(os.Environ(), "RMW_IMPLEMENTATION="+rmw, "ROS_DOMAIN_ID="+strconv.Itoa(domain), "ROS_LOCALHOST_ONLY="+localhostOnly)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	type record struct {
		Ready       bool     `json:"ready"`
		Temperature *float64 `json:"temperature"`
		FrameID     string   `json:"frame_id"`
		Sec         int64    `json:"sec"`
		Nanosec     int64    `json:"nanosec"`
		Timing      *struct {
			FrameID    string            `json:"frame_id"`
			Sec        int64             `json:"sec"`
			Nanosec    int64             `json:"nanosec"`
			Statuses   int               `json:"statuses"`
			Level      int               `json:"level"`
			Name       string            `json:"name"`
			Message    string            `json:"message"`
			HardwareID string            `json:"hardware_id"`
			Values     map[string]string `json:"values"`
		} `json:"timing"`
		Graph *struct {
			Types            []string `json:"types"`
			Publishers       int      `json:"publishers"`
			TimingTypes      []string `json:"timing_types"`
			TimingPublishers int      `json:"timing_publishers"`
		} `json:"graph"`
	}
	var records []record
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		var r record
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			continue
		}
		if r.Ready && isolated {
			// The app is running: from now on the agent's list of ROS 2 apps
			// names its process, as containerd's does for a real app.
			appPID.Store(uint32(cmd.Process.Pid))
		}
		if r.Temperature != nil || r.Graph != nil || r.Timing != nil {
			records = append(records, r)
		}
	}
	subscriberError := ""
	if err := scanner.Err(); err != nil {
		subscriberError = err.Error()
	}
	if err := cmd.Wait(); err != nil {
		if subscriberError != "" {
			subscriberError += "; "
		}
		subscriberError += err.Error()
	}
	observation := struct {
		SchemaVersion       int      `json:"schema_version"`
		ObservedAt          int64    `json:"observed_at_unix_nanos"`
		Scenario            string   `json:"scenario"`
		RMW                 string   `json:"rmw"`
		Isolated            bool     `json:"isolated"`
		ExpectedSamples     int      `json:"expected_samples"`
		Topic               string   `json:"topic"`
		SubscriberSucceeded bool     `json:"subscriber_succeeded"`
		SubscriberError     string   `json:"subscriber_error,omitempty"`
		SupervisorConnected bool     `json:"supervisor_connected"`
		Records             []record `json:"records"`
	}{
		SchemaVersion:       1,
		ObservedAt:          time.Now().UnixNano(),
		Scenario:            "paired-temperature",
		RMW:                 rmw,
		Isolated:            isolated,
		ExpectedSamples:     count,
		Topic:               topic,
		SubscriberSucceeded: subscriberError == "",
		SubscriberError:     subscriberError,
		SupervisorConnected: supervisor.IsPairingConnected(pairing),
		Records:             records,
	}
	encoded, err := json.Marshal(observation)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("WENDY_E2E_OBSERVATION:%s\n", encoded)
}
