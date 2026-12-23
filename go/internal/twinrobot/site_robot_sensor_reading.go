package twinrobot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/unitree"
	"github.com/wendylabsinc/wendy/go/internal/twincapture"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SensorReading reports arrival of physical sensor data. A sensor receipt is
// deliberately separate from a synchronized camera/LiDAR exposure or a map pose.
type SensorReading struct {
	BatteryPercent          *int      `json:"-"`
	BatteryObserved         time.Time `json:"-"`
	DisplayKeyframe         []byte
	DisplayCameraReceived   time.Time
	DisplayScan             sitenav.VoxelMap
	DisplayOdometry         sitenav.Pose
	DisplayObserved         time.Time
	Camera, Lidar, Odometry bool
	Received                time.Time
	Snapshot                SiteRobotSnapshot
	Reason                  string
}

// RoomDisplayListener receives already requested topics synchronously. A
// listener must never block the reader, request topics or mutate the packet.
type RoomDisplayListener func(*pb.UnitreeTopicMessage, time.Duration)

// Go2Battery accepts only a matching, bounded low-state message and an
// integral percentage. The stream owner checks the gateway receipt time.
func Go2Battery(t *pb.UnitreeTopicMessage) *int {
	var payload struct {
		Topic string
		Data  struct {
			BMS struct{ SOC *int } `json:"bms_state"`
		}
	}
	if t.GetTopic() != sitenav.JointTopic || t.Binary || len(t.Data) > 64<<10 || json.Unmarshal(t.Data, &payload) != nil || payload.Topic != t.Topic {
		return nil
	}
	soc := payload.Data.BMS.SOC
	if soc == nil || *soc < 0 || *soc > 100 {
		return nil
	}
	return soc
}

// ReadGo2Sensors releases the subscription on return or request cancellation.
// This observer has no command transport, controller loop or operator lease.
func ReadGo2Sensors(ctx context.Context, conn grpc.ClientConnInterface, serial string, geometry *SiteFusionRequest, capture *twincapture.Recorder, listeners ...RoomDisplayListener) (SensorReading, error) {
	return readGo2Sensors(ctx, conn, serial, geometry, capture, false, listeners)
}

// ReadGo2RoomTelemetry requests only the BMS and, when needed, the two
// localization topics. It has no video subscription or raw stream recorder.
func ReadGo2RoomTelemetry(ctx context.Context, conn grpc.ClientConnInterface, serial string, geometry *SiteFusionRequest, listeners ...RoomDisplayListener) (SensorReading, error) {
	return readGo2Sensors(ctx, conn, serial, geometry, nil, true, listeners)
}

// A registered display fix has only horizontal coordinates. Use the same
// measured floor as localization, never an assumed zero elevation.
func (q SiteFusionRequest) RoomFloorY() (float64, error) {
	mesh, err := fusionTriangles(q.Architecture)
	if err != nil {
		return 0, err
	}
	room, err := sitenav.RoomFromMesh(mesh)
	return room.FloorY, err
}

func readGo2Sensors(ctx context.Context, conn grpc.ClientConnInterface, serial string, geometry *SiteFusionRequest, capture *twincapture.Recorder, metadataOnly bool, listeners []RoomDisplayListener) (SensorReading, error) {
	var out SensorReading
	timeout := 3 * time.Second
	if metadataOnly {
		timeout = 700 * time.Millisecond
	}
	sample, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// LAN setup can add one slow clock round trip. Retry without relaxing
	// the same 50 ms upper bound used by the native Go2 controller.
	clockClient := pb.NewWendyTimeSyncServiceClient(conn)
	var clockSent time.Time
	var offset time.Duration
	for attempt := 0; attempt < 3; attempt++ {
		clockSent = time.Now()
		clock, err := clockClient.GetClock(sample, &pb.GetClockRequest{})
		if err != nil {
			return out, err
		}
		var ok bool
		offset, ok = robotClockSample(clockSent, time.Now(), clock.GetUnixNanos())
		if ok {
			break
		}
		if attempt == 2 {
			return out, errors.New("gateway clock measurement unavailable")
		}
	}
	topics := []string{sitenav.PoseTopic, sitenav.CloudTopic, displayregistration.OdometryTopic}
	if metadataOnly {
		topics = []string{sitenav.JointTopic}
		if geometry != nil {
			topics = append(topics, sitenav.PoseTopic, sitenav.CloudTopic)
		}
	} else if len(listeners) != 0 {
		topics = append(topics, sitenav.JointTopic)
	}
	stream, err := pb.NewWendyUnitreeRobotServiceClient(conn).Stream(sample, &pb.UnitreeStreamRequest{Serial: serial, Topics: topics, Video: !metadataOnly})
	if err != nil {
		return out, err
	}
	observerCtx, stop := context.WithCancel(ctx)
	defer stop()
	observer := newSiteRobot(observerCtx, stop, nil, serial)
	observer.observed.SetArrivalTiming(false)
	observer.observed.ClockOffset = offset
	var cameraAt, lidarAt, odometryAt, firstComplete time.Time
	var cameraRTP uint32
	var display displayScanSampler
	for {
		m, err := stream.Recv()
		if err != nil {
			if metadataOnly && errors.Is(err, io.EOF) && out.BatteryPercent != nil && ctx.Err() == nil {
				break // The BMS can still be valid without a complete scan.
			}
			if status.Code(err) == codes.DeadlineExceeded && sample.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				break
			}
			return SensorReading{}, err
		}
		now := time.Now()
		if f := m.GetVideo(); !metadataOnly && f != nil {
			received := time.Unix(0, f.ReceivedUnixNanos).Add(-offset)
			if received.After(clockSent) && sitenav.Fresh(received, now) && len(f.Annexb) > 0 {
				if unitree.IsH264Keyframe(f.Annexb) && len(f.Annexb) <= 2<<20 {
					out.DisplayKeyframe = f.Annexb
					out.DisplayCameraReceived = received
				}
				if cameraAt.IsZero() {
					if unitree.IsH264Keyframe(f.Annexb) {
						cameraRTP = f.RtpTimestamp
						cameraAt = received
					}
				} else if received.After(cameraAt) && f.RtpTimestamp != cameraRTP {
					out.Camera = true
					cameraAt = received
					cameraRTP = f.RtpTimestamp
				}
			}
		}
		if t := m.GetTopic(); t != nil {
			if !metadataOnly && t.Topic != sitenav.JointTopic {
				capture.Topic(serial, t)
			}
			received := time.Unix(0, t.ReceivedUnixNanos).Add(-offset)
			if !received.After(clockSent) || !sitenav.Fresh(received, now) {
				continue
			}
			for _, listen := range listeners {
				listen(t, offset)
			}
			if metadataOnly {
				if t.Topic == sitenav.JointTopic {
					if soc := Go2Battery(t); soc != nil && !received.After(now) {
						out.BatteryPercent, out.BatteryObserved = soc, received
						if geometry == nil || out.Lidar && out.Odometry && observer.observed.IdleMeasurementsReady(now) == nil {
							break
						}
					}
					continue
				}
				if geometry == nil || (t.Topic != sitenav.PoseTopic && t.Topic != sitenav.CloudTopic) {
					continue
				}
			}
			// A display listener must not change the inputs to localization.
			if t.Topic == sitenav.JointTopic {
				continue
			}
			if t.Topic == displayregistration.OdometryTopic {
				if pose, ok := displayregistration.ParseOdometry(t, now, offset); ok && pose.Captured.After(clockSent) {
					if display.pose(pose) {
						out.DisplayObserved = time.Time{}
						out.DisplayScan = sitenav.VoxelMap{}
					}
				} else {
					display = displayScanSampler{}
					out.DisplayObserved = time.Time{}
					out.DisplayScan = sitenav.VoxelMap{}
				}
				continue
			}
			observer.receiveObservationLocked(t.Topic, t.Data, t.Binary, time.Unix(0, t.ReceivedUnixNanos), now)
			switch t.Topic {
			case sitenav.CloudTopic:
				// A coarse capture clock can still carry a valid, newly received map.
				if received.After(lidarAt) {
					if grid, err := sitenav.DecodeVoxelMap(t.Data, t.Binary); err == nil && grid.Count() > 0 {
						if !metadataOnly {
							display.add(&out, grid, received, offset)
						}
						out.Lidar = !lidarAt.IsZero()
						lidarAt = received
					}
				}
			case sitenav.PoseTopic:
				if observer.observed.PoseFault == "" && !observer.observed.Pose.Captured.IsZero() && received.After(odometryAt) {
					out.Odometry = !odometryAt.IsZero()
					odometryAt = received
				}
			}
		}
		if metadataOnly && out.Lidar && out.Odometry && out.BatteryPercent != nil && observer.observed.IdleMeasurementsReady(now) == nil {
			break
		}
		if out.Camera && out.Lidar && out.Odometry {
			// A second cloud can arrive just before the stationary odometry
			// baseline is long enough. Allow the next few packets to form a pair.
			if !out.DisplayObserved.IsZero() || display.last.Captured.IsZero() {
				break
			}
			if firstComplete.IsZero() {
				firstComplete = now
			} else if now.Sub(firstComplete) >= 300*time.Millisecond {
				break
			}
		}
	}
	out.Snapshot = observer.Status()
	if geometry != nil && out.Snapshot.IdleMeasurementsReady && out.Lidar && out.Odometry {
		match := sample
		if metadataOnly {
			// Leave time to report the BMS even when the map cannot be matched.
			var stopMatch context.CancelFunc
			match, stopMatch = context.WithDeadline(ctx, clockSent.Add(800*time.Millisecond))
			defer stopMatch()
		}
		result := observer.LocalizeCommand(match, *geometry)
		out.Snapshot = result.Snapshot
		out.Reason = result.Message
	} else if out.Snapshot.TimingUnavailable {
		out.Reason = "The LiDAR capture timestamp is too coarse to locate the Go2 in this room."
	} else {
		out.Reason = "Waiting for a room alignment from timestamped LiDAR and odometry."
	}
	// Only recent receipts can keep sensor indicators lit. Expiration uses the
	// oldest active source so a fast video stream cannot extend a stale map.
	now := time.Now()
	for _, source := range []struct {
		on *bool
		at time.Time
	}{{&out.Camera, cameraAt}, {&out.Lidar, lidarAt}, {&out.Odometry, odometryAt}} {
		*source.on = *source.on && now.Sub(source.at) < 3*time.Second
		if *source.on && (out.Received.IsZero() || source.at.Before(out.Received)) {
			out.Received = source.at
		}
	}
	return out, nil
}
