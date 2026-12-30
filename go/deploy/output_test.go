package deploy_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type outputSequence struct {
	responses []*pb.RunContainerLayersResponse
	err       error
}

func (s *outputSequence) Recv() (*pb.RunContainerLayersResponse, error) {
	if len(s.responses) == 0 {
		return nil, s.err
	}
	r := s.responses[0]
	s.responses = s.responses[1:]
	return r, nil
}
func TestOutputAcknowledgement(t *testing.T) {
	started := &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}
	out := &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_StdoutOutput{StdoutOutput: &pb.RunContainerLayersResponse_ConsoleOutput{Data: []byte("out")}}}
	stderr := &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_StderrOutput{StderrOutput: &pb.RunContainerLayersResponse_ConsoleOutput{Data: []byte("err")}}}
	for _, tc := range []struct {
		name     string
		stream   outputSequence
		detached bool
		want     deploy.OutputState
		events   string
		err      error
	}{
		{"no response", outputSequence{nil, context.Canceled}, false, deploy.OutputState{}, "", context.Canceled},
		{"output without ack", outputSequence{[]*pb.RunContainerLayersResponse{out}, io.EOF}, false, deploy.OutputState{Received: true}, "out", nil},
		{"detached", outputSequence{[]*pb.RunContainerLayersResponse{out, started, stderr}, context.Canceled}, true, deploy.OutputState{Received: true, Started: true}, "out+", nil},
		{"duplicate ack", outputSequence{[]*pb.RunContainerLayersResponse{out, started, started, stderr}, context.Canceled}, false, deploy.OutputState{Received: true, Started: true}, "out+err", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events string
			monitor := deploy.Output{
				Detached: tc.detached,
				Started:  func(*pb.RunContainerLayersResponse_Started) { events += "+" },
				Stdout:   func(b []byte) { events += string(b) },
				Stderr:   func(b []byte) { events += string(b) },
			}
			state, err := monitor.Read(&tc.stream)
			if state != tc.want || !errors.Is(err, tc.err) || events != tc.events {
				t.Fatalf("state %+v, err %v, events %q", state, err, events)
			}
			if tc.detached && len(tc.stream.responses) != 1 {
				t.Fatal("read beyond acknowledgement")
			}
		})
	}
}
