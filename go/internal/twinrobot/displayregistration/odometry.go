package displayregistration

import (
	"encoding/json"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"math"
	"time"
)

const OdometryTopic = "rt/utlidar/robot_pose"

// ParseOdometry preserves the timestamp from the robot's LiDAR odometry header.
func ParseOdometry(packet *pb.UnitreeTopicMessage, now time.Time, clockOffset time.Duration) (sitenav.Pose, bool) {
	var doc struct {
		Topic string
		Data  struct {
			Header struct {
				Frame string `json:"frame_id"`
				Stamp struct{ Sec, Nanosec int64 }
			}
			Pose struct {
				Position    *struct{ X, Y, Z *float64 }
				Orientation *struct{ X, Y, Z, W *float64 }
			}
		}
	}
	if packet == nil || packet.Topic != OdometryTopic || packet.Binary || len(packet.Data) > 16<<10 || json.Unmarshal(packet.Data, &doc) != nil || doc.Topic != OdometryTopic {
		return sitenav.Pose{}, false
	}
	h, p, q := doc.Data.Header, doc.Data.Pose.Position, doc.Data.Pose.Orientation
	if h.Frame != "odom" || h.Stamp.Sec <= 0 || h.Stamp.Nanosec < 0 || h.Stamp.Nanosec >= 1e9 || p == nil || q == nil || p.X == nil || p.Y == nil || p.Z == nil || q.X == nil || q.Y == nil || q.Z == nil || q.W == nil {
		return sitenav.Pose{}, false
	}
	x, y, z, w := *q.X, *q.Y, *q.Z, *q.W
	norm := x*x + y*y + z*z + w*w
	pos := sitenav.Point{X: *p.X, Y: *p.Y}
	if math.Abs(norm-1) > .005 || !pos.Valid() || math.Abs(*p.Z) > 1000 {
		return sitenav.Pose{}, false
	}
	captured := time.Unix(h.Stamp.Sec, h.Stamp.Nanosec).Add(-clockOffset)
	received := time.Unix(0, packet.ReceivedUnixNanos).Add(-clockOffset)
	if !sitenav.Fresh(captured, now) || !sitenav.Fresh(received, now) {
		return sitenav.Pose{}, false
	}
	return sitenav.Pose{Position: pos, Height: *p.Z, Yaw: math.Atan2(2*(w*z+x*y), norm-2*(y*y+z*z)), Pitch: math.Asin(math.Max(-1, math.Min(1, 2*(w*y-z*x)))), Roll: math.Atan2(2*(w*x+y*z), norm-2*(x*x+y*y)), Captured: captured, Received: received}, true
}
