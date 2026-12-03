package services

import agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"

// Not a value of the VideoCodec wire enum: it must never be written to a
// VideoFrame that leaves the agent. Negative, so that no number the contract
// gives a codec later can be this one.
const videoCodecMJPEG agentpb.VideoCodec = -1

func codecIsOnTheWire(codec agentpb.VideoCodec) bool {
	_, defined := agentpb.VideoCodec_name[int32(codec)]
	return defined
}

// codecIndexName is the codec an episode's frame index stores: the contract's
// name for a codec that has one, and for JPEG frames a name of the episode
// format's own, which no contract defines.
func codecIndexName(codec agentpb.VideoCodec) string {
	if codec == videoCodecMJPEG {
		return "VIDEO_CODEC_MJPEG"
	}
	return codec.String()
}
