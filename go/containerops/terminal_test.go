package containerops_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/wendylabsinc/wendy/go/containerops"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type terminalClient struct {
	pb.WendyContainerServiceClient
	stream *terminalStream
}

func (c terminalClient) ExecContainer(ctx context.Context, _ ...grpc.CallOption) (pb.WendyContainerService_ExecContainerClient, error) {
	c.stream.ctx = ctx
	return c.stream, nil
}

type terminalStream struct {
	pb.WendyContainerService_ExecContainerClient
	ctx        context.Context
	requests   []*pb.ExecContainerRequest
	sending    atomic.Bool
	closeCount int
	frames     []*pb.ExecContainerResponse
	eof        bool
	sendErr    error
}

func (s *terminalStream) Send(r *pb.ExecContainerRequest) error {
	if !s.sending.CompareAndSwap(false, true) {
		return errors.New("concurrent sends")
	}
	defer s.sending.Store(false)
	runtime.Gosched()
	if s.closeCount != 0 {
		return errors.New("send after half-close")
	}
	s.requests = append(s.requests, r)
	return s.sendErr
}

func (s *terminalStream) CloseSend() error {
	if !s.sending.CompareAndSwap(false, true) {
		return errors.New("concurrent CloseSend")
	}
	defer s.sending.Store(false)
	s.closeCount++
	return nil
}

func (s *terminalStream) Recv() (*pb.ExecContainerResponse, error) {
	if len(s.frames) > 0 {
		f := s.frames[0]
		s.frames = s.frames[1:]
		return f, nil
	}
	if s.eof {
		return nil, io.EOF
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func openTerminal(t *testing.T, s *terminalStream) *containerops.Terminal {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	session, err := containerops.OpenTerminal(ctx, terminalClient{stream: s}, "app", []string{"sh", "-l"}, 40, 120)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestTerminalSendsStartResizesAndHalfCloses(t *testing.T) {
	s := &terminalStream{frames: []*pb.ExecContainerResponse{
		{ResponseType: &pb.ExecContainerResponse_StdoutData{StdoutData: []byte("out")}},
		{ResponseType: &pb.ExecContainerResponse_StderrData{StderrData: []byte("err")}},
		{ResponseType: &pb.ExecContainerResponse_ExitCode{ExitCode: 7}},
	}}
	session := openTerminal(t, s)
	start := s.requests[0].GetStart()
	if !start.GetTty() || start.GetAppName() != "app" || !slices.Equal(start.GetCommand(), []string{"sh", "-l"}) || start.GetTermSize().GetRows() != 40 || start.GetTermSize().GetCols() != 120 {
		t.Fatalf("bad start %v", start)
	}
	if err := session.Resize(50, 200); err != nil {
		t.Fatal(err)
	}
	if size := s.requests[1].GetResize(); size.GetRows() != 50 || size.GetCols() != 200 {
		t.Fatalf("bad resize %v", size)
	}
	data := strings.Repeat("x", 70000)
	if err := session.CopyInput(strings.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	var input bytes.Buffer
	for _, frame := range s.requests[2:] {
		if len(frame.GetStdinData()) > 32<<10 {
			t.Fatal("oversize stdin frame")
		}
		input.Write(frame.GetStdinData())
	}
	if input.String() != data {
		t.Fatal("input did not round trip")
	}
	if err := session.CloseWrite(); err != nil || s.closeCount != 1 {
		t.Fatalf("CloseWrite count=%d err=%v", s.closeCount, err)
	}
	if err := session.Resize(60, 100); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("late resize err=%v", err)
	}
	var stdout, stderr bytes.Buffer
	code, err := session.Wait(&stdout, &stderr)
	if err != nil || code != 7 || stdout.String() != "out" || stderr.String() != "err" {
		t.Fatalf("code=%d out=%q errout=%q err=%v", code, stdout.String(), stderr.String(), err)
	}
	if s.ctx.Err() == nil {
		t.Fatal("stream not released")
	}
}

func TestTerminalSerializesSendAndClose(t *testing.T) {
	s := &terminalStream{}
	session := openTerminal(t, s)
	var group sync.WaitGroup
	for range 40 {
		group.Go(func() {
			if _, err := session.Write([]byte("x")); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				t.Error(err)
			}
		})
		group.Go(func() {
			if err := session.Resize(24, 80); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				t.Error(err)
			}
		})
	}
	group.Go(func() {
		if err := session.CloseWrite(); err != nil {
			t.Error(err)
		}
	})
	group.Wait()
	if s.closeCount != 1 {
		t.Fatalf("closed %d times", s.closeCount)
	}
}

func TestTerminalReportsFailures(t *testing.T) {
	t.Run("truncated", func(t *testing.T) {
		session := openTerminal(t, &terminalStream{eof: true})
		if _, err := session.Wait(nil, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
	})
	t.Run("local input", func(t *testing.T) {
		session := openTerminal(t, &terminalStream{})
		cause := errors.New("input failure")
		if err := session.CopyInput(iotest.ErrReader(cause)); !errors.Is(err, cause) {
			t.Fatal(err)
		}
		if _, err := session.Wait(nil, nil); !errors.Is(err, cause) {
			t.Fatal(err)
		}
	})
	t.Run("input failure preserves RPC code", func(t *testing.T) {
		s := &terminalStream{}
		session := openTerminal(t, s)
		s.sendErr = status.Error(codes.Unavailable, "unavailable")
		if _, err := session.Write([]byte("x")); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
		if _, err := session.Wait(nil, nil); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
	})
	t.Run("send EOF still delivers exit", func(t *testing.T) {
		s := &terminalStream{frames: []*pb.ExecContainerResponse{{ResponseType: &pb.ExecContainerResponse_ExitCode{ExitCode: 9}}}}
		session := openTerminal(t, s)
		s.sendErr = io.EOF
		if _, err := session.Write([]byte("x")); err != io.EOF {
			t.Fatal(err)
		}
		if code, err := session.Wait(nil, nil); err != nil || code != 9 {
			t.Fatal(code, err)
		}
	})
	t.Run("start failure releases stream", func(t *testing.T) {
		s := &terminalStream{sendErr: status.Error(codes.PermissionDenied, "denied")}
		_, err := containerops.OpenTerminal(t.Context(), terminalClient{stream: s}, "app", []string{"sh"}, 24, 80)
		if status.Code(err) != codes.PermissionDenied || s.ctx.Err() == nil {
			t.Fatalf("err=%v canceled=%v", err, s.ctx.Err())
		}
	})
	t.Run("no implicit program", func(t *testing.T) {
		if _, err := containerops.OpenTerminal(t.Context(), nil, "app", nil, 24, 80); err == nil {
			t.Fatal("accepted missing command")
		}
	})
}
