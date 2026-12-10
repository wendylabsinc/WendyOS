package twinrobot

import (
	"context"
	"errors"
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

// ReadGo2Sensors releases the subscription on return or request cancellation.
// This observer has no command transport, controller loop or operator lease.
func ReadGo2Sensors(ctx context.Context, conn grpc.ClientConnInterface, serial string, geometry *SiteFusionRequest, capture *twincapture.Recorder) (SensorReading, error) {
	var out SensorReading
	sample, cancel := context.WithTimeout(ctx, 3*time.Second)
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
	stream, err := pb.NewWendyUnitreeRobotServiceClient(conn).Stream(sample, &pb.UnitreeStreamRequest{Serial: serial, Topics: []string{sitenav.PoseTopic, sitenav.CloudTopic, displayregistration.OdometryTopic}, Video: true})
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
			if status.Code(err) == codes.DeadlineExceeded && sample.Err() == context.DeadlineExceeded && ctx.Err() == nil {
				break
			}
			return SensorReading{}, err
		}
		now := time.Now()
		if f := m.GetVideo(); f != nil {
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
			capture.Topic(serial, t)
			received := time.Unix(0, t.ReceivedUnixNanos).Add(-offset)
			if !received.After(clockSent) || !sitenav.Fresh(received, now) {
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
						display.add(&out, grid, received, offset)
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
		result := observer.LocalizeCommand(sample, *geometry)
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
