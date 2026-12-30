package camera_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type clientFunc func(context.Context, *pb.StreamVideoRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error)

func (f clientFunc) StreamVideo(ctx context.Context, req *pb.StreamVideoRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
	return f(ctx, req, opts...)
}

type stream struct {
	grpc.ClientStream
	frame *pb.VideoFrame
	err   error
}

func (s *stream) Recv() (*pb.VideoFrame, error) { return s.frame, s.err }

func missing(id string) error {
	return streamreason.New(codes.FailedPrecondition, "login required", streamreason.IPCameraNoCredentials, map[string]string{"device_id": id})
}

func TestOpenCredentialRetry(t *testing.T) {
	for _, phase := range []string{"open", "receive"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			req := &pb.StreamVideoRequest{StableId: "camera", Codec: pb.VideoCodec_VIDEO_CODEC_RAW}
			opt := grpc.MaxCallRecvMsgSize(8 << 20)
			frame := &pb.VideoFrame{Data: []byte("frame")}
			starts, resolved := 0, 0
			client := clientFunc(func(got context.Context, r *pb.StreamVideoRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
				starts++
				if got != ctx || req != r || len(opts) != 1 || opts[0] != opt {
					t.Fatal("subscription arguments changed")
				}
				if starts == 1 {
					if phase == "open" {
						return nil, missing("203")
					}
					return &stream{err: missing("203")}, nil
				}
				return &stream{frame: frame}, nil
			})
			sub, err := camera.Open(ctx, client, req, func(got context.Context, id uint32) error {
				resolved++
				if got != ctx || id != 203 {
					t.Fatal("wrong resolver arguments")
				}
				return nil
			}, opt)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got, err := sub.Recv(); err != nil || got != frame {
					t.Fatalf("Recv = %v, %v", got, err)
				}
			}
			if starts != 2 || resolved != 1 {
				t.Fatalf("starts=%d resolved=%d", starts, resolved)
			}
		})
	}
}

func TestOpenStops(t *testing.T) {
	login := missing("204")
	denied := errors.New("declined")
	for _, tc := range []struct {
		name                         string
		failure                      error
		noResolver, failOpen, cancel bool
		resolveErr, want             error
		starts, resolves             int
	}{
		{name: "no resolver", failure: login, noResolver: true, want: login, starts: 1},
		{name: "other status", failure: denied, want: denied, starts: 1},
		{name: "end", failure: io.EOF, want: io.EOF, starts: 1},
		{name: "invalid ID", failure: missing("abc"), starts: 1},
		{name: "overflow", failure: missing("4294967296"), starts: 1},
		{name: "missing detail", failure: status.Error(codes.FailedPrecondition, "login required"), starts: 1},
		{name: "resolver error", failure: login, resolveErr: denied, want: denied, starts: 1, resolves: 1},
		{name: "cancel during resolution", failure: login, cancel: true, want: context.Canceled, starts: 1, resolves: 1},
		{name: "repeated receive failure", failure: login, want: login, starts: 2, resolves: 1},
		{name: "open then receive failure", failure: login, failOpen: true, want: login, starts: 2, resolves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			starts, resolves := 0, 0
			client := clientFunc(func(context.Context, *pb.StreamVideoRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[pb.VideoFrame], error) {
				starts++
				if tc.failOpen && starts == 1 {
					return nil, tc.failure
				}
				return &stream{err: tc.failure}, nil
			})
			resolve := func(context.Context, uint32) error {
				resolves++
				if tc.cancel {
					cancel()
				}
				return tc.resolveErr
			}
			if tc.noResolver {
				resolve = nil
			}
			sub, err := camera.Open(ctx, client, &pb.StreamVideoRequest{}, resolve)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				tc.want = tc.failure
			}
			if _, err := sub.Recv(); err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if starts != tc.starts || resolves != tc.resolves {
				t.Fatalf("starts=%d resolves=%d, want %d/%d", starts, resolves, tc.starts, tc.resolves)
			}
		})
	}
}
