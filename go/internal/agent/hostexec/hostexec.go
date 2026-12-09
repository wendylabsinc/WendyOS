//go:build unix

// Package hostexec runs an interactive login shell (or an explicit command) on
// the device host with a PTY. It is the host-level analogue of container exec:
// containerd owns the PTY for in-container exec, but a host shell needs its own
// os/exec + pty path.
package hostexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"

	"github.com/creack/pty"
	"github.com/wendylabsinc/wendy/go/internal/shared/oomscore"
)

// Spawner runs a host PTY session. It holds no state; New returns a ready value.
type Spawner struct{}

// New returns a host shell spawner.
func New() *Spawner { return &Spawner{} }

// Run starts command (or root's login shell when command is empty) attached to a
// newly allocated PTY, copies stdin into the PTY and PTY output into stdout,
// applies window resizes ([rows, cols]) until the resize channel closes, and
// returns the child's exit code. stderr is merged into the PTY master, so all
// output arrives via stdout.
//
// The resize goroutine unwinds on its own once the child exits, so it never
// leaks. The stdin goroutine (io.Copy from stdin into the PTY) blocks on the
// stdin read, so the caller must close the stdin reader on every path that ends
// a session (including error and cancellation) or each session leaks it.
func (Spawner) Run(ctx context.Context, command []string, stdin io.Reader, stdout io.Writer, resize <-chan [2]uint32) (int, error) {
	argv := command
	if len(argv) == 0 {
		argv = []string{loginShell()}
	}

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	oomscore.ResetChild(cmd)
	cmd.Env = append(os.Environ(), "HOME=/root", "TERM=xterm-256color")
	// Start in root's home only when running as root with /root present — that is
	// the on-device case (the agent runs as root and /root exists). Bare existence
	// is not enough: on a non-root box /root can exist as 0700 root:root, and
	// chdir(2) into it during pty.Start would fail with EACCES. Off the device
	// (dev/test/non-root CI) leave cmd.Dir unset so the child inherits the working
	// directory and the shell still starts.
	if os.Geteuid() == 0 {
		if fi, statErr := os.Stat("/root"); statErr == nil && fi.IsDir() {
			cmd.Dir = "/root"
		}
	}

	ptmx, err := pty.Start(cmd)
	if err != nil {
		return 0, fmt.Errorf("starting host pty for %q: %w", argv[0], err)
	}

	// Apply resizes until the channel closes or the session ends. stop ends
	// the goroutine as soon as the child exits or ctx ends — we cannot wait for
	// the caller to close resize, because the caller closes it only after
	// receiving the exit code that Run returns here (that would deadlock).
	// resizeStopped closes once the goroutine has fully unwound and is
	// guaranteed to touch ptmx no more, so ptmx.Close never races pty.Setsize on
	// the pty fd (pty.Setsize reads ptmx.Fd() without the poll.FD refcount that
	// Close takes).
	stop := make(chan struct{})
	resizeStopped := make(chan struct{})
	go func() {
		defer close(resizeStopped)
		for {
			select {
			case sz, ok := <-resize:
				if !ok {
					return
				}
				_ = pty.Setsize(ptmx, &pty.Winsize{Rows: uint16(sz[0]), Cols: uint16(sz[1])})
			case <-stop:
				return
			}
		}
	}()
	var closeOnce sync.Once
	closePTY := func() {
		closeOnce.Do(func() {
			close(stop)
			<-resizeStopped
			_ = ptmx.Close()
		})
	}

	// When ctx ends (the caller's access ended, or the client left), kill the
	// shell's process group, which pty.Start made a new session, and close the
	// PTY: a background job still holding the PTY would otherwise keep the
	// output copy below blocked and run on as root.
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			closePTY()
		case <-stop:
		}
	}()

	// stdin -> PTY master. Returns when the handler closes the stdin reader.
	go func() { _, _ = io.Copy(ptmx, stdin) }()

	// PTY master -> stdout. Returns when the child exits and the master EOFs,
	// or when ctx ends and the master is closed.
	_, _ = io.Copy(stdout, ptmx)

	waitErr := cmd.Wait()
	closePTY()

	return exitCode(waitErr), nil
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return 1
}

// loginShell resolves root's login shell from /etc/passwd, falling back to $SHELL
// and then /bin/sh.
func loginShell() string {
	if sh := shellFromPasswd("/etc/passwd", "root"); sh != "" {
		return sh
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return "/bin/sh"
}

// shellFromPasswd returns the login shell (7th field) for username in a
// passwd-format file, or "" if the file is unreadable or the user is absent.
func shellFromPasswd(path, username string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), ":")
		if len(fields) >= 7 && fields[0] == username {
			return fields[6]
		}
	}
	return ""
}
