//go:build darwin || linux || windows

package processoutput

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestCaptureFailureExcerpt(t *testing.T) {
	var console, log bytes.Buffer
	capture := New(&console, io.Discard, &log, false, nil)
	capture.Write([]byte("hidden\r\n\x1b[31mcompiler ER"))
	capture.Write([]byte("ROR\x1b[0m: missing header\n"))
	for i := range 250 {
		fmt.Fprintf(capture, "detail %d\n", i)
	}
	fmt.Fprint(capture, "final message")
	if console.Len() != 0 {
		t.Fatal("quiet output to a pipe should wait until failure")
	}
	if err := capture.Finish(true); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(console.String(), "\n"), "\n")
	if len(lines) != 200 || lines[0] != "compiler ERROR: missing header" || lines[len(lines)-1] != "final message" {
		t.Fatalf("unexpected excerpt of %d lines, first %q and last %q", len(lines), lines[0], lines[len(lines)-1])
	}
	if !strings.HasPrefix(log.String(), "hidden\r\n\x1b[31mcompiler ERROR\x1b[0m") || !strings.HasSuffix(log.String(), "final message") {
		t.Fatal("capture changed the log bytes")
	}
}

func TestCaptureVerboseAndFallback(t *testing.T) {
	const output = "CMake stopped\r\nno diagnostics"
	for _, verbose := range []bool{false, true} {
		var console, log bytes.Buffer
		capture := New(&console, io.Discard, &log, verbose, nil)
		fmt.Fprint(capture, output)
		if err := capture.Finish(true); err != nil {
			t.Fatal(err)
		}
		want := "CMake stopped\nno diagnostics\n"
		if verbose {
			want = output
		}
		if console.String() != want || log.String() != output {
			t.Fatalf("verbose=%v, console=%q, log=%q", verbose, console.String(), log.String())
		}
	}
}
