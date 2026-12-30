package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/muesli/cancelreader"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func TestAttachCommand(t *testing.T) {
	if got := attachCommand(nil); !slices.Equal(got, []string{"claude"}) {
		t.Fatalf("default command = %q", got)
	}
	explicit := []string{"bash", "-l"}
	if got := attachCommand(explicit); !slices.Equal(got, explicit) {
		t.Fatalf("explicit command = %q", got)
	}
}

func TestAttachInputFailurePreventsExec(t *testing.T) {
	in, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer writer.Close()
	failure := errors.New("reader unavailable")
	openInput := func(*os.File) (cancelreader.CancelReader, error) { return nil, failure }
	// A nil client makes any attempt to open the exec stream fail the test.
	err = runAttachTerminal(t.Context(), nil, "app", []string{"sh"}, in, io.Discard, io.Discard, openInput)
	if !errors.Is(err, failure) {
		t.Fatalf("expected reader failure, got %v", err)
	}
}

// A remote process can exit while local stdin remains open and idle. A
// leftover reader would consume the next command's input.
func TestAttachTerminalStopsBlockedPipeReader(t *testing.T) {
	in, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer writer.Close()
	client := newAttachExecTestClient(t, func(stream pb.WendyContainerService_ExecContainerServer) error {
		start, err := stream.Recv()
		if err != nil {
			return err
		}
		if !start.GetStart().GetTty() {
			return errors.New("missing terminal")
		}
		input, err := stream.Recv()
		if err != nil {
			return err
		}
		if string(input.GetStdinData()) != "first" {
			return fmt.Errorf("input %q", input.GetStdinData())
		}
		if err := stream.Send(&pb.ExecContainerResponse{ResponseType: &pb.ExecContainerResponse_StdoutData{StdoutData: []byte("done")}}); err != nil {
			return err
		}
		return stream.Send(&pb.ExecContainerResponse{ResponseType: &pb.ExecContainerResponse_ExitCode{ExitCode: 4}})
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := io.WriteString(writer, "first"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runAttachTerminal(ctx, client, "app", []string{"sh"}, in, &out, io.Discard, attachReader)
	}()
	select {
	case err := <-done:
		if err == nil || err.Error() != "remote process exited with code 4" || out.String() != "done" {
			t.Fatalf("output=%q err=%v", out.String(), err)
		}
	case <-ctx.Done():
		t.Fatal("remote exit stalled on local stdin")
	}
	if _, err := io.WriteString(writer, "next"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	got, err := io.ReadAll(in)
	if err != nil || string(got) != "next" {
		t.Fatalf("remaining input=%q err=%v", got, err)
	}
}

type attachExecTestServer struct {
	pb.UnimplementedWendyContainerServiceServer
	exec func(pb.WendyContainerService_ExecContainerServer) error
}

func (s *attachExecTestServer) ExecContainer(stream pb.WendyContainerService_ExecContainerServer) error {
	return s.exec(stream)
}

func newAttachExecTestClient(t *testing.T, exec func(pb.WendyContainerService_ExecContainerServer) error) pb.WendyContainerServiceClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterWendyContainerServiceServer(server, &attachExecTestServer{exec: exec})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	conn, err := grpc.NewClient("passthrough:///attach-test",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewWendyContainerServiceClient(conn)
}
