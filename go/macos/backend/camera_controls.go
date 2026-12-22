package backend

import (
	"errors"
	cameraclient "github.com/wendylabsinc/wendy/go/camera"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// CameraControls uses the selected session and inventory identity so a stale
// settings sheet cannot address a camera on a newly selected device.
func (b *Backend) CameraControls(session uint64, camera uint32, stableID string, name string, value int32) ([]*pb.CameraControl, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("camera controls require a device session")
	}
	if err := b.validSession(session); err != nil {
		return nil, err
	}
	if b.lite != nil {
		if name != "" {
			return nil, errors.New("this device does not expose adjustable camera controls")
		}
		return nil, nil
	}
	device := b.cameraDevices[camera]
	if device == nil || (stableID != "" && device.GetStableId() != stableID) {
		return nil, errors.New("camera identity changed; refresh cameras")
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return cameraclient.Controls(ctx, conn.VideoService, camera, name, value)
}
