package commands

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type recordingClient struct {
	pb.ROS2ServiceClient
	stream *recordingStream
}

func (c recordingClient) RecordBag(ctx context.Context, _ ...grpc.CallOption) (pb.ROS2Service_RecordBagClient, error) {
	c.stream.ctx = ctx
	return c.stream, nil
}

type recordingStream struct {
	pb.ROS2Service_RecordBagClient
	ctx         context.Context
	interrupt   context.CancelFunc
	closed      chan struct{}
	started     bool
	startErr    error
	terminalErr error
}

func (s *recordingStream) Send(*pb.RecordROS2BagRequest) error { return nil }
func (s *recordingStream) CloseSend() error                    { close(s.closed); return nil }
func (s *recordingStream) Recv() (*pb.RecordROS2BagResponse, error) {
	if s.startErr != nil {
		return nil, s.startErr
	}
	if !s.started {
		s.started = true
		return &pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_RECORDING, BagName: "example", Message: "one graph"}, nil
	}
	if s.interrupt != nil {
		s.interrupt()
		select {
		case <-s.closed:
		case <-s.ctx.Done():
			return nil, s.ctx.Err()
		}
	}
	if s.terminalErr != nil {
		return nil, s.terminalErr
	}
	return &pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_STOPPED, BagName: "example"}, nil
}

func TestROS2BagRecordingOutput(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		topics                        []string
		interrupt                     bool
		terminalErr                   error
		description, success, wantErr string
	}{
		{"finished", nil, false, nil, "all topics", "Recording finished: example", ""},
		{"stopped", []string{"/alpha", "/beta"}, true, nil, "/alpha, /beta", "Recording stopped. Download it with: wendy device ros2 bag download example", ""},
		{"unconfirmed", nil, true, io.EOF, "all topics", "", ""},
		{"stop timeout", nil, true, context.DeadlineExceeded, "all topics", "", "timed out waiting for recording to stop. Check the bag on the device with `wendy device ros2 bag list`"},
		{"transport failure", nil, false, status.Error(codes.FailedPrecondition, "missing graph"), "all topics", "", "missing graph"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			stream := &recordingStream{closed: make(chan struct{}), terminalErr: tc.terminalErr}
			if tc.interrupt {
				stream.interrupt = cancel
			}
			var err error
			stderr := captureStderr(t, func() { err = recordROS2Bag(ctx, recordingClient{stream: stream}, nil, tc.topics, "") })
			if tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) || tc.wantErr == "" && err != nil {
				t.Fatalf("error=%v, want %q", err, tc.wantErr)
			}
			for _, line := range []string{"Recording " + tc.description + " to bag \"example\" on the device. Press ctrl-c to stop.", "Note: one graph", tc.success} {
				if !strings.Contains(stderr, line) {
					t.Errorf("missing %q in %q", line, stderr)
				}
			}
			if tc.success == "" && (strings.Contains(stderr, "finished") || strings.Contains(stderr, "stopped")) {
				t.Errorf("unexpected success in %q", stderr)
			}
		})
	}
}

func TestROS2BagStartupTimeout(t *testing.T) {
	stream := &recordingStream{startErr: status.Error(codes.DeadlineExceeded, "startup timed out")}
	if err := recordROS2Bag(t.Context(), recordingClient{stream: stream}, nil, nil, ""); err != errROS2Timeout {
		t.Fatalf("expected preparation advice, got %v", err)
	}
}
