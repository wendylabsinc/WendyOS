package services

import (
	"testing"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestVideoCodecMJPEGIsNotAWireEnumValue(t *testing.T) {
	if name, defined := agentpb.VideoCodec_name[int32(videoCodecMJPEG)]; defined {
		t.Fatalf("videoCodecMJPEG (%d) collides with wire enum value %q", int32(videoCodecMJPEG), name)
	}
	if number, defined := agentpb.VideoCodec_value[codecIndexName(videoCodecMJPEG)]; defined {
		t.Fatalf("the contract now names %s (%d): JPEG frames take that value and this agent-only one goes", codecIndexName(videoCodecMJPEG), number)
	}
	if codecIsOnTheWire(videoCodecMJPEG) {
		t.Fatal("JPEG frames would leave the agent under a contract codec")
	}
}

func TestCodecIndexName(t *testing.T) {
	for codec, want := range map[agentpb.VideoCodec]string{
		videoCodecMJPEG:                     "VIDEO_CODEC_MJPEG",
		agentpb.VideoCodec_VIDEO_CODEC_H264: "VIDEO_CODEC_H264",
		agentpb.VideoCodec_VIDEO_CODEC_VP8:  "VIDEO_CODEC_VP8",
		agentpb.VideoCodec_VIDEO_CODEC_RAW:  "VIDEO_CODEC_RAW",
	} {
		if got := codecIndexName(codec); got != want {
			t.Errorf("codecIndexName(%d) = %q, want %q", int32(codec), got, want)
		}
	}
}
