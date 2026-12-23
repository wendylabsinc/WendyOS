package services

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func TestStreamROSH264(t *testing.T) {
	s := &VideoService{logger: zap.NewNop()}
	ch := make(chan ros2camera.Frame, 2)
	now := time.Now()
	want := h264Stream(4, h264TestSPS, h264TestPPS0, h264TestIDR)
	ch <- ros2camera.Frame{Data: want, Captured: now, Sequence: 23, Sequenced: true}
	ch <- ros2camera.Frame{Data: h264Stream(4, h264TestIDR), Captured: now, Sequence: 24, Sequenced: true}
	n := 0
	emit := s.nativeH264Emit("/dev/video128", func(b []byte, stamp frameTimestamp, codec agentpb.VideoCodec) bool {
		if !bytes.Equal(b, want) || codec != agentpb.VideoCodec_VIDEO_CODEC_H264 || !stamp.native || !stamp.auAligned ||
			stamp.wallNs != uint64(now.UnixNano()) || stamp.sequence != 23+uint32(n) || !stamp.sequenceValid {
			t.Fatalf("unexpected access unit %x at %+v", b, stamp)
		}
		n++
		return n < 2
	})
	if err := streamROSH264(t.Context(), ch, emit); err != nil || n != 2 {
		t.Fatalf("got %d frames, error %v", n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := streamROSH264(ctx, ch, emit); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(ch)
	if err := streamROSH264(t.Context(), ch, emit); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		if err := streamROSH264(t.Context(), make(chan ros2camera.Frame), nil); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
	})
}
