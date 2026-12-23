package twin

import (
	"bytes"
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// A new Unitree subscription can switch LiDAR on. Only an independently
// authorized recording or display source can supply these read-only tools.
// No watcher retains a raw packet after its request ends.
type roomGo2Observations struct {
	mu       sync.Mutex
	waiting  map[*roomGo2Wait]struct{}
	position roomGo2Reading
	joints   map[jointSource]*jointPose
}

type roomGo2Wait struct {
	serial, frame, digest string
	packets               chan roomGo2Packet
}

type roomGo2Packet struct {
	topic  *pb.UnitreeTopicMessage
	offset time.Duration
	stream *byte
}

func (r *roomGo2Observations) listen(serial, frame, digest string) twinrobot.RoomDisplayListener {
	stream := new(byte)
	return func(topic *pb.UnitreeTopicMessage, offset time.Duration) {
		bms := topic.Topic == sitenav.JointTopic
		if bms {
			r.observeJoints(jointSource{serial, frame, digest}, topic, offset)
		}
		if !bms && topic.Topic != sitenav.CloudTopic && topic.Topic != sitenav.PoseTopic {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		for w := range r.waiting {
			if w.serial != serial || bms != (w.frame == "") || !bms && (!strings.EqualFold(w.frame, frame) || w.digest != digest) {
				continue
			}
			select {
			case w.packets <- roomGo2Packet{topic, offset, stream}:
			default:
				// A missing frame breaks continuity. End this read without
				// slowing the recording or treating a gap as a measurement.
				close(w.packets)
				delete(r.waiting, w)
			}
		}
	}
}

func (r *roomGo2Observations) read(ctx context.Context, serial, frame, digest string) roomGo2Observation {
	start := time.Now()
	wait := &roomGo2Wait{serial: serial, frame: frame, digest: digest, packets: make(chan roomGo2Packet, 16)}
	unavailable := roomGo2Observation{Status: "unavailable", Reason: "Waiting for an active Go2 tracking source.", Inactive: true}
	r.mu.Lock()
	if len(r.waiting) >= 4 {
		r.mu.Unlock()
		return roomGo2Observation{Status: "unavailable", Reason: "The gateway is busy reading Go2 observations."}
	}
	if r.waiting == nil {
		r.waiting = make(map[*roomGo2Wait]struct{})
	}
	r.waiting[wait] = struct{}{}
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.waiting, wait); r.mu.Unlock() }()

	var scan roomScanPair
	var stream *byte
	for i := 0; ctx.Err() == nil; i++ {
		select {
		case <-ctx.Done():
			return unavailable
		case packet, ok := <-wait.packets:
			if !ok {
				return roomGo2Observation{Status: "unavailable", Reason: "Interrupted Go2 stream."}
			}
			t := packet.topic
			received := time.Unix(0, t.ReceivedUnixNanos).Add(-packet.offset)
			now := time.Now()
			if !received.After(start) || !sitenav.Fresh(received, now) {
				continue
			}
			if frame == "" {
				if percent := twinrobot.Go2Battery(t); percent != nil && !received.After(now) {
					return roomGo2Observation{Serial: serial, Battery: percent, Observed: roomClock(received)}
				}
				if i >= 11 {
					return unavailable
				}
				continue
			}
			unavailable = roomGo2Observation{Status: "unavailable", Reason: "Waiting for two fresh Go2 scans and timestamped odometry."}
			// A recording may reopen its subscription during this request.
			// Never form a pair from packets from separate subscriptions.
			if stream != packet.stream {
				stream, scan = packet.stream, roomScanPair{}
				scan.observed.SetArrivalTiming(true)
			}
			out, done := scan.next(packet, received, now, start)
			if done {
				if out == nil || ctx.Err() != nil {
					return unavailable
				}
				out.Serial, out.Frame, out.Digest = serial, frame, digest
				out.Model3D = &go2Model
				out.JointPose = r.readJoints(serial, frame, digest, twinrobot.SiteRobotSnapshot{})
				return *out
			}
		}
	}
	return unavailable
}

func roomClock(at time.Time) float64 { return float64(at.UnixNano()) / 1e9 }

type roomScanPair struct {
	observed                          sitenav.Observations
	previous                          []byte
	lastCloud, lastPose, cloudReceipt time.Time
}

// Arrival timing is only a display aid. The controller and capture-time
// localization use their own observations and never receive this estimate.
func (s *roomScanPair) next(packet roomGo2Packet, received, now, start time.Time) (*roomGo2Observation, bool) {
	o, t := &s.observed, packet.topic
	o.ClockOffset = packet.offset
	if t.Topic == sitenav.CloudTopic {
		if !received.After(s.cloudReceipt) {
			return nil, true
		}
		s.cloudReceipt = received
		if o.Pose.Captured.IsZero() {
			return nil, false
		}
	}
	var points []byte
	o.DisplayPoints = func(vertices []sitenav.Vertex) {
		if s.previous != nil {
			points = encodeGo2DisplayPoints(vertices, o.Pose.Position, o.FloorHeight)
		}
	}
	if err := o.Receive(t.Topic, t.Data, t.Binary, received, now); err != nil {
		return nil, !((s.previous == nil && t.Topic == sitenav.CloudTopic) || sitenav.TransientPoseError(err))
	}
	if t.Topic == sitenav.PoseTopic {
		return nil, o.Pose.Captured.IsZero()
	}
	now = time.Now()
	if o.PoseFault != "" || o.Ready(now) != nil || !sitenav.Fresh(o.CloudReceived, now) || !o.Pose.Captured.After(start) ||
		!o.CloudReceived.After(s.lastCloud) || !o.Pose.Captured.After(s.lastPose) || bytes.Equal(t.Data, s.previous) {
		return nil, false
	}
	if !sitenav.Fresh(s.lastCloud, now) || !sitenav.Fresh(s.lastPose, now) {
		s.previous, s.lastCloud, s.lastPose = t.Data, o.CloudReceived, o.Pose.Captured
		return nil, false
	}
	if len(points) == 0 {
		return nil, true
	}
	timing := "capture"
	if o.UsingArrivalTime {
		timing = "arrival"
	}
	observed := min(o.CloudAt.UnixNano(), o.CloudReceived.UnixNano(), o.Pose.Received.UnixNano(), o.Pose.Captured.UnixNano())
	pose := roomGo2Pose{X: o.Pose.Position.X, Y: o.Pose.Position.Y, Heading: o.Pose.Yaw}
	if !validDisplayPose(&pose) {
		return nil, true
	}
	return &roomGo2Observation{Observed: float64(observed) / 1e9, Timing: timing, Points: points, Odometry: &pose}, true
}

// Five-centimetre XYZ triples in odometry axes, relative to the robot and
// observed floor. Sample across the whole cloud to keep high wall returns.
func encodeGo2DisplayPoints(vertices []sitenav.Vertex, origin sitenav.Point, floor float64) []byte {
	const limit = 100000
	inRange := func(p sitenav.Vertex) bool {
		return math.Abs(p.X-origin.X) <= 6.3 && math.Abs(p.Y-origin.Y) <= 6.3 && p.Z-floor >= -.25 && p.Z-floor <= 1.8
	}
	count := 0
	for _, p := range vertices {
		if inRange(p) {
			count++
		}
	}
	encode := func(value float64) byte { return byte(math.Round(value/.05) + 128) }
	out := make([]byte, 0, min(count, limit)*3)
	remaining := 0
	for _, p := range vertices {
		if !inRange(p) {
			continue
		}
		remaining += min(count, limit)
		if remaining < count {
			continue
		}
		remaining -= count
		out = append(out, encode(p.X-origin.X), encode(p.Y-origin.Y), encode(p.Z-floor))
	}
	return out
}
