package sensorlink

import (
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
)

func TestAssemblerFrameLimit(t *testing.T) {
	payload := make([]byte, MaxFrameBytes+1)
	var a Assembler
	add := func(chunk, flags uint32, size int) *SensorFrame {
		return a.Add(&pb.SensorData{ChannelId: 1, FrameSeq: 2, ChunkSeq: chunk, Flags: flags, Payload: payload[:size]})
	}
	for _, flags := range []uint32{0, FlagLastChunk} {
		add(0, 0, 1)
		if add(0, flags, MaxFrameBytes+1) != nil || a.partial[1] != nil {
			t.Fatalf("oversized first chunk returned or retained a frame (flags %d)", flags)
		}
		if add(1, FlagLastChunk, 1) != nil {
			t.Fatal("continued a discarded frame")
		}
		if f := add(0, FlagLastChunk, MaxFrameBytes); f == nil || len(f.Payload) != MaxFrameBytes {
			t.Fatal("failed to recover with a single frame at the limit")
		}
	}
	add(0, 0, 1)
	if add(1, FlagLastChunk, MaxFrameBytes) != nil || a.partial[1] != nil {
		t.Fatal("oversized multipart frame returned or retained")
	}
	add(0, 0, 1)
	if f := add(1, FlagLastChunk, MaxFrameBytes-1); f == nil || len(f.Payload) != MaxFrameBytes {
		t.Fatal("failed to recover with a multipart frame at the limit")
	}
}
