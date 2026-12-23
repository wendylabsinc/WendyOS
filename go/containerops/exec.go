package containerops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/clouddefaults"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func execStart(app string, command []string, size *agentpb.WindowSize) *agentpb.ExecContainerRequest {
	return &agentpb.ExecContainerRequest{RequestType: &agentpb.ExecContainerRequest_Start{
		Start: &agentpb.ExecContainerRequest_ExecStart{AppName: app, Command: command, Tty: size != nil, TermSize: size},
	}}
}

func execInput(data []byte) *agentpb.ExecContainerRequest {
	return &agentpb.ExecContainerRequest{RequestType: &agentpb.ExecContainerRequest_StdinData{StdinData: data}}
}

// OpenExec adapts non-TTY exec stdin/stdout to a byte stream.
// Callers supply a fixed command; stderr never enters the forwarded protocol.
func OpenExec(ctx context.Context, client agentpb.WendyContainerServiceClient, app string, command []string, label string) (net.Conn, error) {
	execCtx, cancel := context.WithCancel(ctx)
	stream, err := client.ExecContainer(execCtx)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("opening %s: %w", label, err)
	}
	if err := stream.Send(execStart(app, command, nil)); err != nil {
		cancel()
		return nil, fmt.Errorf("starting %s: %w", label, err)
	}

	// Only the receive pump accesses stderr. Retain a bounded tail so a failed
	// exec reports its diagnostics without accumulating arbitrary process output.
	const stderrLimit = 4096
	var stderr []byte
	relayError := func(err error) error {
		if detail := strings.TrimSpace(string(stderr)); detail != "" {
			return fmt.Errorf("%s: %w: %s", label, err, detail)
		}
		return fmt.Errorf("%s: %w", label, err)
	}
	tunnel := clouddefaults.PipeBrokerTunnel(func() ([]byte, bool, error) {
		for {
			resp, err := stream.Recv()
			if err != nil {
				if err == io.EOF {
					return nil, false, relayError(io.ErrUnexpectedEOF)
				}
				return nil, false, relayError(err)
			}
			switch value := resp.GetResponseType().(type) {
			case *agentpb.ExecContainerResponse_StdoutData:
				return value.StdoutData, false, nil
			case *agentpb.ExecContainerResponse_StderrData:
				data := value.StderrData
				if len(data) >= stderrLimit {
					stderr = append(stderr[:0], data[len(data)-stderrLimit:]...)
				} else {
					if extra := len(stderr) + len(data) - stderrLimit; extra > 0 {
						stderr = stderr[extra:]
					}
					stderr = append(stderr, data...)
				}
			case *agentpb.ExecContainerResponse_ExitCode:
				if value.ExitCode != 0 {
					return nil, false, relayError(fmt.Errorf("exited with code %d", value.ExitCode))
				}
				return nil, true, nil
			}
		}
	}, func(data []byte, halfClose bool) error {
		if halfClose {
			// runTunnelUplink calls CloseSend after this marker and any queued
			// data. It is the sole sender, including the half-close operation.
			return nil
		}
		return stream.Send(execInput(data))
	}, stream.CloseSend)
	return &execConnection{Conn: tunnel, cancel: cancel}, nil
}

type execConnection struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *execConnection) Close() error {
	c.cancel()
	return c.Conn.Close()
}

// The shared pipe preserves its terminal error using a broker-specific wrapper.
// This connection uses agent exec, so expose its original relay error instead.
func connectionError(err error) error {
	var closed *clouddefaults.TunnelClosedError
	if errors.As(err, &closed) {
		return closed.Reason
	}
	return err
}

func (c *execConnection) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	return n, connectionError(err)
}

func (c *execConnection) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	return n, connectionError(err)
}
