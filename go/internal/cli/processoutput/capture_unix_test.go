//go:build darwin || linux

package processoutput

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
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

	var log bytes.Buffer
	gray := func(line string) string { return "\x1b[38;5;240m" + line + "\x1b[0m" }
	capture := New(terminal, io.Discard, &log, false, gray)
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
	if log.String() != "Installing ESP-IDF toolchain...\n  -- - Installing foo-bar\n  - -- \nBuilding Wendy Lite...\n -- a very long compiler line\n" {
		t.Fatalf("unexpected build log %q", log.String())
	}
}

func TestCaptureVerboseStreams(t *testing.T) {
	var stdout, stderr, log bytes.Buffer
	capture := New(&stdout, &stderr, &log, true, nil)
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
	if got := log.String(); got != stdout.String()+stderr.String() && got != stderr.String()+stdout.String() {
		t.Fatalf("unexpected combined log %q", got)
	}
}

func TestCaptureCancellationStopsChild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	capture := New(io.Discard, io.Discard, writer, true, nil)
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
