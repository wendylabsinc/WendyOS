package containerops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Terminal runs a command in a container with a pseudo-terminal. A single
// caller drains output with Wait. Input, resize and CloseWrite can run
// concurrently. Call Close when abandoning a session before Wait.
type Terminal struct {
	stream pb.WendyContainerService_ExecContainerClient
	ctx    context.Context
	cancel context.CancelCauseFunc

	// gRPC permits one sender, including CloseSend, alongside the receiver.
	sendMu      sync.Mutex
	inputClosed bool
}

// OpenTerminal starts an explicit command with an initial terminal size.
// The caller owns local terminal modes and any operating-system signals.
func OpenTerminal(ctx context.Context, client pb.WendyContainerServiceClient, app string, command []string, rows, cols uint32) (*Terminal, error) {
	if strings.TrimSpace(app) == "" {
		return nil, errors.New("a container name is required")
	}
	if len(command) == 0 || command[0] == "" {
		return nil, errors.New("a command is required")
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stream, err := client.ExecContainer(ctx)
	if err != nil {
		cancel(err)
		return nil, fmt.Errorf("opening exec stream: %w", err)
	}
	if err := stream.Send(execStart(app, command, &pb.WindowSize{Rows: rows, Cols: cols})); err != nil {
		cancel(err)
		return nil, fmt.Errorf("sending exec start: %w", err)
	}
	return &Terminal{stream: stream, ctx: ctx, cancel: cancel}, nil
}

// Write sends a chunk of stdin. It does not retain the caller's buffer.
func (t *Terminal) Write(p []byte) (int, error) {
	// A source implementing io.WriterTo may hand us an entire file. Limit
	// each message independently of the caller's write size.
	written := 0
	for len(p) > 0 {
		n := min(len(p), 32<<10)
		if err := t.send(execInput(bytes.Clone(p[:n]))); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// Resize changes the dimensions of the remote pseudo-terminal.
func (t *Terminal) Resize(rows, cols uint32) error {
	return t.send(&pb.ExecContainerRequest{RequestType: &pb.ExecContainerRequest_Resize{Resize: &pb.WindowSize{Rows: rows, Cols: cols}}})
}

// CloseWrite signals stdin EOF. Further writes and resizes are rejected.
// Wait can still drain output and read the process exit code.
func (t *Terminal) CloseWrite() error { return t.send(nil) }

func (t *Terminal) send(req *pb.ExecContainerRequest) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	if t.inputClosed {
		if req == nil {
			return nil
		}
		return io.ErrClosedPipe
	}
	if err := context.Cause(t.ctx); err != nil {
		return err
	}
	var err error
	if req == nil {
		t.inputClosed = true
		err = t.stream.CloseSend()
	} else {
		err = t.stream.Send(req)
	}
	// gRPC may return EOF when the peer has finished. Wait must still read
	// any pending output, exit code or RPC status from the receive side.
	if err != nil && !errors.Is(err, io.EOF) {
		t.cancel(err)
	}
	return err
}

// CopyInput forwards stdin until EOF, then closes the input side. A local
// read error terminates the session so Wait can report the failure. The
// caller must interrupt a blocked local reader when Wait returns.
func (t *Terminal) CopyInput(in io.Reader) error {
	if _, err := io.Copy(t, in); err != nil {
		if !errors.Is(err, io.EOF) {
			t.cancel(err)
		}
		return err
	}
	return t.CloseWrite()
}

// Wait writes output in wire order and returns the remote process status.
// Pass nil to discard either output.
// A nonzero exit code is distinct from an RPC or local I/O failure. A stream
// that ends without an exit frame returns io.ErrUnexpectedEOF.
func (t *Terminal) Wait(stdout, stderr io.Writer) (int32, error) {
	defer t.Close()
	for {
		frame, err := t.stream.Recv()
		if cause := context.Cause(t.ctx); cause != nil {
			return 0, cause
		}
		if errors.Is(err, io.EOF) {
			return 0, io.ErrUnexpectedEOF
		}
		if err != nil {
			return 0, err
		}
		var out io.Writer
		var data []byte
		switch value := frame.GetResponseType().(type) {
		case *pb.ExecContainerResponse_StdoutData:
			out, data = stdout, value.StdoutData
		case *pb.ExecContainerResponse_StderrData:
			out, data = stderr, value.StderrData
		case *pb.ExecContainerResponse_ExitCode:
			return value.ExitCode, nil
		default:
			continue
		}
		if out == nil {
			continue
		}
		if n, err := out.Write(data); err != nil {
			return 0, err
		} else if n != len(data) {
			return 0, io.ErrShortWrite
		}
	}
}

// Close cancels both sides, including blocked RPC reads and writes.
func (t *Terminal) Close() error { t.cancel(nil); return nil }
