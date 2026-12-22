//go:build darwin || linux

package processoutput

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestCaptureTerminalProgress(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer terminal.Close()
	if err := pty.Setsize(terminal, &pty.Winsize{Rows: 24, Cols: 20}); err != nil {
		t.Fatal(err)
	}

	log := testLog(t)
	gray := func(line string) string { return "\x1b[38;5;240m" + line + "\x1b[0m" }
	capture := New(terminal, io.Discard, log, false, gray)
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, "sh", "-c", "printf ' -- a very long compiler line\n' >&2")
	capture.StartStep("Installing ESP-IDF toolchain...")
	capture.Write([]byte("  -- - Installing foo-bar\n  - -- \n"))
	capture.StartStep("Building Wendy Lite...")
	if err := capture.Run(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if err := capture.Finish(false); err != nil {
		t.Fatal(err)
	}

	want := "Installing ESP-IDF toolchain...\r\n" + "\r\x1b[2K" + gray("Installing foo-bar") +
		"\r\x1b[2KBuilding Wendy Lite...\r\n" + "\r\x1b[2K" + gray("a very long compil…") + "\r\x1b[2K"
	got := make([]byte, len(want))
	if _, err := io.ReadFull(master, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("unexpected terminal output %q", got)
	}
	if got := readLog(t, log); got != "Installing ESP-IDF toolchain...\n  -- - Installing foo-bar\n  - -- \nBuilding Wendy Lite...\n -- a very long compiler line\n" {
		t.Fatalf("unexpected build log %q", got)
	}
}

func TestCaptureTerminalFailure(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer terminal.Close()
	if err := pty.Setsize(terminal, &pty.Winsize{Rows: 24, Cols: 40}); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	log := testLog(t)
	capture := New(terminal, &stderr, log, false, nil)
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, "sh", "-c", "printf 'compiling\n'; printf 'missing header\n' >&2; exit 1")
	if err := capture.Run(ctx, cmd); err == nil {
		t.Fatal("expected build failure")
	}
	if stderr.Len() != 0 || !capture.painted {
		t.Fatal("expected only the live progress line before failure reporting")
	}
	if err := capture.Finish(true); err != nil {
		t.Fatal(err)
	}
	if capture.painted || stderr.String() != "missing header\n\n" {
		t.Fatalf("progress still visible = %v, stderr = %q", capture.painted, stderr.String())
	}
}

func TestCaptureVerboseStreams(t *testing.T) {
	var stdout, stderr bytes.Buffer
	log := testLog(t)
	capture := New(&stdout, &stderr, log, true, nil)
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, "sh", "-c", "printf 'compiling\n'; printf 'missing header\n' >&2; exit 1")
	if err := capture.Run(ctx, cmd); err == nil {
		t.Fatal("expected build failure")
	}
	if err := capture.Finish(true); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "compiling\n" || stderr.String() != "missing header\n" {
		t.Fatalf("stdout = %q, stderr = %q", stdout.String(), stderr.String())
	}
	// The two pipes can be drained in either order.
	if got := readLog(t, log); got != stdout.String()+stderr.String() && got != stderr.String()+stdout.String() {
		t.Fatalf("unexpected combined log %q", got)
	}
}

func TestCaptureFailedCommandStderr(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"generic EIM message", "printf 'Error executing CLI: Command failed to execute' >&2; exit 1", "Error executing CLI: Command failed to execute\n\n"},
		{"stdout only", "printf 'failed\n'; exit 1", "\n"},
		{"failure after success", "", "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := testLog(t)
			capture := New(&stdout, &stderr, log, false, nil)
			ctx := t.Context()
			if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", "printf 'warning' >&2")); err != nil {
				t.Fatal(err)
			}
			io.WriteString(capture, "compiling\n")
			if tc.script != "" {
				if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", tc.script)); err == nil {
					t.Fatal("expected build failure")
				}
			}
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want {
				t.Fatalf("stdout = %q, stderr = %q, want %q on stderr", stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}

func TestCaptureFailureBeforeRetry(t *testing.T) {
	const first = "\nerrors found in the log:\nfirst.c:1: error: first failure\n"
	for _, tc := range []struct{ name, retry, want string }{
		{"stderr", "echo 'retry failed' >&2", "retry failed\n\n"},
		{"stdout only", "echo 'retry.c:2: error: retry failed'", "\nerrors found in the log:\nretry.c:2: error: retry failed\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			log := testLog(t)
			capture := New(io.Discard, &stderr, log, false, nil)
			ctx := t.Context()
			run := func(script string) {
				t.Helper()
				if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", script)); err == nil {
					t.Fatal("expected command failure")
				}
			}
			run("echo 'first.c:1: error: first failure'; exit 1")
			capture.ShowCommandFailure()
			if got := stderr.String(); got != first {
				t.Fatalf("before retry: %q", got)
			}
			capture.StartStep("Retrying...")
			run(tc.retry + "; exit 1")
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			if got := stderr.String(); got != first+tc.want {
				t.Fatalf("after retry: %q", got)
			}
			if got := readLog(t, log); !strings.HasPrefix(got, "first.c:1: error: first failure\nRetrying...\n") || !strings.HasSuffix(got, "retry failed\n") {
				t.Fatalf("incomplete log: %q", got)
			}
		})
	}
}

func TestCaptureResetAfterOverflow(t *testing.T) {
	var stderr bytes.Buffer
	capture := New(io.Discard, &stderr, testLog(t), false, nil)
	ctx := t.Context()
	// A failed first attempt must not affect the next command's first line.
	if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", "printf '%0524300d' 0 >&2; exit 1")); err == nil {
		t.Fatal("expected first command to fail")
	}
	if !capture.stderrBuf.discarded {
		t.Fatal("expected the first command to overflow the buffer")
	}
	if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", "printf 'first\nsecond\n' >&2; exit 1")); err == nil {
		t.Fatal("expected second command to fail")
	}
	if err := capture.Finish(true); err != nil {
		t.Fatal(err)
	}
	if got := stderr.String(); got != "first\nsecond\n\n" {
		t.Fatalf("unexpected stderr: %.40q", got)
	}
}

// cancelOn cancels when text reaches the console.
type cancelOn struct {
	text   string
	cancel context.CancelFunc
}

func (w cancelOn) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.text) {
		w.cancel()
	}
	return len(p), nil
}

func TestCaptureCancellationCallsCommandCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	capture := New(cancelOn{"ready", cancel}, io.Discard, testLog(t), true, nil)
	cmd := exec.CommandContext(ctx, "sh", "-c", "echo ready; exec sleep 30")
	released := false
	cmd.Cancel = func() error {
		released = true
		return nil
	}
	if err := capture.Run(ctx, cmd); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if !released {
		t.Fatal("the command's own Cancel was not called")
	}
	if cmd.ProcessState == nil || cmd.ProcessState.Success() {
		t.Fatal("the command was not stopped")
	}
}

func TestCaptureCancellationLetsCommandCleanUp(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lock := filepath.Join(t.TempDir(), "index.lock")
	capture := New(cancelOn{"ready", cancel}, io.Discard, testLog(t), true, nil)
	// The process that holds the lock is not the one that Run started.
	script := `sh -c 'trap "rm \"$1\"; exit 1" TERM; : > "$1"; echo ready; while :; do sleep 0.05; done' sh "$1" & wait`
	if err := capture.Run(ctx, exec.CommandContext(ctx, "sh", "-c", script, "sh", lock)); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command could not remove its lock: %v", err)
	}
}

func TestCaptureCancellationKillsStubbornCommand(t *testing.T) {
	oldGrace, oldDelay := stopGrace, waitDelay
	stopGrace, waitDelay = 100*time.Millisecond, 30*time.Second
	t.Cleanup(func() { stopGrace, waitDelay = oldGrace, oldDelay })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	capture := New(cancelOn{"ready", cancel}, io.Discard, testLog(t), true, nil)
	start := time.Now()
	cmd := exec.CommandContext(ctx, "sh", "-c", "trap '' TERM; echo ready; sleep 30; sleep 30")
	if err := capture.Run(ctx, cmd); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	// Run returns before waitDelay only once every process of the command has
	// closed its output, which a stopped process does as it dies.
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("a process of the command ran for %s after its cancellation", elapsed)
	}
}

func TestCaptureCancellationStopsChild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	capture := New(writer, io.Discard, testLog(t), true, nil)
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & printf ready; wait")
	done := make(chan error, 1)
	go func() { done <- capture.Run(ctx, cmd) }()

	ready := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(reader, make([]byte, len("ready")))
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("build exited before it was ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("build never became ready")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("descendant still holds the output pipe")
	}
}
