package commands

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/muesli/cancelreader"
	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/containerops"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"golang.org/x/term"
)

// Only the command-line interface selects a default program.
func attachCommand(cmd []string) []string {
	if len(cmd) == 0 {
		return []string{"claude"}
	}
	return cmd
}

// termSize returns the current terminal size as (rows, cols), defaulting to a
// sane 24x80 when stdin is not a sized terminal.
func termSize(fd int) (rows, cols uint32) {
	w, h, err := term.GetSize(fd)
	if err != nil || w == 0 || h == 0 {
		return 24, 80
	}
	return uint32(h), uint32(w)
}

func newDeviceAttachCmd() *cobra.Command {
	return &cobra.Command{
		Hidden: true,
		Use:    "attach <app> [-- command...]",
		Short:  "Attach an interactive PTY to a running app's container",
		Long: "Attach an interactive terminal to a running app's container, running\n" +
			"`claude` by default (or a command given after `--`). Used to drive the\n" +
			"claude-on-device app, but works for execing into any running container.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := args[0]
			var execCmd []string
			if d := cmd.ArgsLenAtDash(); d >= 0 {
				execCmd = args[d:]
			}
			return runDeviceAttach(cmd, app, execCmd)
		},
	}
}

func runDeviceAttach(cmd *cobra.Command, app string, execCmd []string) error {
	ctx := cmd.Context()
	conn, err := connectToAgent(ctx, SuppressProvisioningHint())
	if err != nil {
		return err
	}
	defer conn.Close()

	return runAttachTerminal(ctx, conn.ContainerService, app, attachCommand(execCmd), os.Stdin, os.Stdout, os.Stderr, attachReader)
}

func runAttachTerminal(ctx context.Context, client pb.WendyContainerServiceClient, app string, command []string,
	in *os.File, stdout, stderr io.Writer, openInput func(*os.File) (cancelreader.CancelReader, error)) error {
	fd := int(in.Fd())
	rows, cols := termSize(fd)
	if term.IsTerminal(fd) {
		oldState, rawErr := term.MakeRaw(fd)
		if rawErr == nil {
			defer func() { _ = term.Restore(fd, oldState) }()
		}
	}

	// OpenTerminal sends the start frame. Finish local setup first so a
	// reader failure cannot leave a command running on the device.
	reader, err := openInput(in)
	if err != nil {
		return fmt.Errorf("opening terminal input: %w", err)
	}
	defer reader.Close()
	session, err := containerops.OpenTerminal(ctx, client, app, command, rows, cols)
	if err != nil {
		return err
	}
	defer session.Close()

	// Stop the watcher explicitly. signal.Stop does not close its channel,
	// and platforms without a resize signal never write to it.
	winch := make(chan os.Signal, 1)
	stopResize := notifyTerminalResize(winch)
	defer stopResize()
	stop := make(chan struct{})
	resized := make(chan struct{})
	go func() {
		defer close(resized)
		for {
			select {
			case <-stop:
				return
			case <-winch:
				if err := session.Resize(termSize(int(in.Fd()))); err != nil {
					return
				}
			}
		}
	}()
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		// Wait reports input errors through the shared session.
		_ = session.CopyInput(reader)
	}()
	code, err := session.Wait(stdout, stderr)
	close(stop)
	if reader.Cancel() {
		<-copied
	}
	<-resized
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("remote process exited with code %d", code)
	}
	return nil
}
