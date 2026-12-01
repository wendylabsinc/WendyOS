package services

import (
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// USB camera sources name the physical port, never a transient V4L2 number.
// Numeric IDs remain accepted by the video RPCs for older clients.
func isCameraSourceID(sourceID string) bool {
	if _, ok := cameraDeviceID(sourceID); ok {
		return true
	}
	return strings.HasPrefix(sourceID, usbThermalHubKeyPrefix) && strings.TrimPrefix(sourceID, usbThermalHubKeyPrefix) != ""
}

func (s *VideoService) cameraSourceDeviceID(sourceID string) (uint32, bool) {
	if stableID, ok := strings.CutPrefix(sourceID, usbThermalHubKeyPrefix); ok {
		return s.resolveUSBThermalStableID(stableID)
	}
	return cameraDeviceID(sourceID)
}

// cameraConsumerKey selects the encoded producer used by viewing, episodes and
// model input. The USB manager remains the single owner of the actual camera.
func (s *VideoService) cameraConsumerKey(src videoSource, devID uint32) (string, error) {
	if src.kind != sourceUSBThermal {
		return src.key, nil
	}
	if s.usbThermalLive != nil {
		s.usbThermalLive.sync()
	}
	if _, ok := s.inProcessCameraByID(devID); !ok {
		return "", status.Error(codes.Unavailable, fmt.Sprintf("camera %s has no encoded preview", src.key))
	}
	return inProcessHubKey(devID), nil
}
