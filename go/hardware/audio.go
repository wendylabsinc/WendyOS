package hardware

import (
	"context"
	"errors"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

func AudioDevices(ctx context.Context, client pb.WendyAudioServiceClient) ([]*pb.AudioDevice, error) {
	response, err := client.ListAudioDevices(ctx, &pb.ListAudioDevicesRequest{})
	if err != nil {
		return nil, err
	}
	return response.GetDevices(), nil
}

// SetDefaultAudio checks that the selected device still exists in the desired direction.
func SetDefaultAudio(ctx context.Context, client pb.WendyAudioServiceClient, id uint32, direction pb.AudioDeviceType) error {
	if id == 0 || (direction != pb.AudioDeviceType_AUDIO_DEVICE_TYPE_INPUT && direction != pb.AudioDeviceType_AUDIO_DEVICE_TYPE_OUTPUT) {
		return errors.New("choose an audio input or output")
	}

	devices, err := AudioDevices(ctx, client)
	if err != nil {
		return err
	}
	found := false
	for _, device := range devices {
		if device.GetDeviceId() == id && device.GetType() == direction {
			found = true
			break
		}
	}
	if !found {
		return errors.New("this audio device is no longer available; refresh the device list")
	}
	response, err := client.SetDefaultAudioDevice(ctx, &pb.SetDefaultAudioDeviceRequest{DeviceId: id})
	if err != nil {
		return err
	}
	if !response.GetSuccess() {
		detail := response.GetErrorMessage()
		if detail == "" {
			detail = "the device could not change its default audio device"
		}
		return errors.New(detail)
	}
	return nil
}
