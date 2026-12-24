package camera

import (
	"errors"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

var (
	// ErrNotFound means that no listed camera matched the selection.
	ErrNotFound = errors.New("no matching camera")
	// ErrAmbiguous means that more than one camera matched the selection.
	ErrAmbiguous = errors.New("multiple matching cameras")
)

// Select returns the unique camera with the given stable ID in a discovery
// snapshot. With an empty stable ID it selects the only camera in the list.
// An explicit numeric ID (including zero) can be sent directly to the agent.
//
// Keep the stable ID on the stream request so the agent can resolve it again
// if device numbers change after discovery.
func Select(devices []*pb.VideoDevice, stableID string) (*pb.VideoDevice, error) {
	var match *pb.VideoDevice
	for _, d := range devices {
		if d == nil || (stableID != "" && d.GetStableId() != stableID) {
			continue
		}
		if match != nil {
			return nil, ErrAmbiguous
		}
		match = d
	}
	if match == nil {
		return nil, ErrNotFound
	}
	return match, nil
}
