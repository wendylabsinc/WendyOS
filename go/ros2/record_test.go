package ros2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type recordServer struct {
	pb.UnimplementedROS2ServiceServer
	run func(pb.ROS2Service_RecordBagServer) error
}

func (s recordServer) RecordBag(stream pb.ROS2Service_RecordBagServer) error {
	return s.run(stream)
}

// Use the real bidi transport in memory. A stop on an already-cancelled
// stream cannot reach this server, even if the client ignores Send's error.
func recordClient(t *testing.T, run func(pb.ROS2Service_RecordBagServer) error) pb.ROS2ServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	srv := grpc.NewServer()
	pb.RegisterROS2ServiceServer(srv, recordServer{run: run})
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///record", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewROS2ServiceClient(conn)
}

func TestRecordBagStopAndFinalize(t *testing.T) {
	for _, tc := range []struct {
		name      string
		final     *pb.RecordROS2BagResponse
		wantError string
	}{
		{"confirmed", &pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_STOPPED, BagName: "saved", Message: "done"}, ""},
		{"closed without confirmation", nil, ""},
		{"failed", &pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_ERROR, Message: "disk full"}, "recording failed: disk full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			topics := []string{"/alpha", "/beta"}
			client := recordClient(t, func(s pb.ROS2Service_RecordBagServer) error {
				msg, err := s.Recv()
				if err != nil {
					return err
				}
				start := msg.GetStart()
				if start == nil || start.DomainId == nil || start.GetDomainId() != 0 || !slices.Equal(start.GetTopics(), topics) || start.GetOutputName() != "requested" {
					return fmt.Errorf("unexpected start %v", start)
				}
				if err := s.Send(&pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_RECORDING, BagName: "assigned", Message: "one graph"}); err != nil {
					return err
				}
				msg, err = s.Recv()
				if err != nil {
					return err
				}
				if msg.GetStop() == nil {
					return errors.New("missing stop")
				}
				if _, err := s.Recv(); err != io.EOF {
					return fmt.Errorf("expected half-close after one stop, got %v", err)
				}
				if tc.final == nil {
					return nil
				}
				return s.Send(tc.final)
			})
			domain := int32(0)
			started := 0
			result, err := RecordBag(ctx, client, RecordOptions{DomainID: &domain, Topics: topics, OutputName: "requested", Started: func(name, message string) {
				started++
				if name != "assigned" || message != "one graph" {
					t.Errorf("start = %q, %q", name, message)
				}
				stop()
			}})
			if started != 1 || !result.StopRequested {
				t.Fatalf("started %d times, result %+v, error %v", started, result, err)
			}
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError || result.Confirmed {
					t.Fatalf("result %+v, error %v", result, err)
				}
				return
			}
			if err != nil || result.Confirmed != (tc.final != nil) || result.BagName != tc.final.GetBagName() || result.Message != tc.final.GetMessage() {
				t.Fatalf("result %+v, error %v", result, err)
			}
		})
	}
}

func TestRecordBagAgentTermination(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     pb.RecordROS2BagResponse_State
		startup   bool
		wantError string
	}{
		{"agent finished", pb.RecordROS2BagResponse_STATE_STOPPED, false, ""},
		{"startup failure", pb.RecordROS2BagResponse_STATE_ERROR, true, "recording failed: failed"},
		{"recorder failure", pb.RecordROS2BagResponse_STATE_ERROR, false, "recording failed: failed"},
		{"early EOF", pb.RecordROS2BagResponse_STATE_UNSPECIFIED, false, "EOF"},
		{"duplicate start", pb.RecordROS2BagResponse_STATE_RECORDING, false, "unexpected recording state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := recordClient(t, func(s pb.ROS2Service_RecordBagServer) error {
				msg, err := s.Recv()
				if err != nil {
					return err
				}
				start := msg.GetStart()
				if start == nil || start.DomainId != nil || len(start.GetTopics()) != 0 || start.GetOutputName() != "" {
					return fmt.Errorf("unexpected start %v", start)
				}
				if !tc.startup {
					if err := s.Send(&pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_RECORDING}); err != nil {
						return err
					}
				}
				if tc.state == pb.RecordROS2BagResponse_STATE_UNSPECIFIED {
					return nil
				}
				return s.Send(&pb.RecordROS2BagResponse{State: tc.state, BagName: "saved", Message: "failed"})
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			started := false
			result, err := RecordBag(ctx, client, RecordOptions{Started: func(string, string) { started = true }})
			if result.StopRequested || started == tc.startup {
				t.Fatalf("started=%v, result=%+v, error=%v", started, result, err)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || result.Confirmed {
					t.Fatalf("result=%+v, error=%v", result, err)
				}
			} else if err != nil || !result.Confirmed || result.BagName != "saved" {
				t.Fatalf("result=%+v, error=%v", result, err)
			}
		})
	}
}

func TestRecordBagCancellationWhileStarting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := recordClient(t, func(s pb.ROS2Service_RecordBagServer) error {
		if _, err := s.Recv(); err != nil {
			return err
		}
		cancel()
		<-s.Context().Done()
		return s.Context().Err()
	})
	result, err := RecordBag(ctx, client, RecordOptions{Started: func(string, string) { t.Error("unconfirmed start") }})
	if !errors.Is(err, context.Canceled) || result.StopRequested || result.Confirmed {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

func TestRecordBagStopTimeoutReleasesRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	released := make(chan struct{})
	client := recordClient(t, func(s pb.ROS2Service_RecordBagServer) error {
		if _, err := s.Recv(); err != nil {
			return err
		}
		if err := s.Send(&pb.RecordROS2BagResponse{State: pb.RecordROS2BagResponse_STATE_RECORDING}); err != nil {
			return err
		}
		<-s.Context().Done()
		close(released)
		return s.Context().Err()
	})
	result, err := RecordBag(ctx, client, RecordOptions{Started: func(string, string) { cancel() }, StopTimeout: 50 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || !result.StopRequested || result.Confirmed {
		t.Fatalf("result=%+v error=%v", result, err)
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("blocked RPC leaked")
	}
}

func TestRecordBagPreservesTransportError(t *testing.T) {
	client := recordClient(t, func(s pb.ROS2Service_RecordBagServer) error {
		if _, err := s.Recv(); err != nil {
			return err
		}
		return status.Error(codes.FailedPrecondition, "no graph")
	})
	_, err := RecordBag(t.Context(), client, RecordOptions{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("transport error=%v", err)
	}
}
