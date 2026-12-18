//go:build darwin || linux || windows

package processoutput

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
)

func testLog(t *testing.T) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "*.log")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func readLog(t *testing.T, file *os.File) string {
	t.Helper()
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCaptureStderrLimit(t *testing.T) {
	const limit = 512 << 10
	for _, size := range []int{0, 1, limit - 1, limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := testLog(t)
			capture := New(&stdout, &stderr, log, false, nil)
			const prefix = "stdout before\n"
			const suffix = "stdout after\n"
			io.WriteString(capture, prefix)
			msg := strings.Repeat("x", size)
			w := stderrWriter{capture}
			io.WriteString(w, msg[:size/2])
			io.WriteString(w, msg[size/2:])
			io.WriteString(capture, suffix)
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Fatal("redirected output must wait for failure")
			}
			if len(capture.stderrBuf.data) != min(size, limit) || cap(capture.stderrBuf.data) > limit {
				t.Fatalf("buffer length %d, capacity %d", len(capture.stderrBuf.data), cap(capture.stderrBuf.data))
			}
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			full := prefix + msg + suffix
			want := msg + "\n"
			if size == 0 {
				want = full
			} else if size > limit {
				want = "…" + msg[size-limit:] + "\n"
			}
			if stdout.Len() != 0 || stderr.String() != want || readLog(t, log) != full {
				t.Fatalf("unexpected output: stdout %d bytes, stderr %d bytes, want %d on stderr", stdout.Len(), stderr.Len(), len(want))
			}
		})
	}
}

func TestCaptureRollingStderr(t *testing.T) {
	const limit = 512 << 10
	fill := strings.Repeat("x", limit)
	line := "kept\nfinal diagnostic"
	aligned := "first line\n" + fill[len("first line\n"):]
	for _, tc := range []struct {
		name   string
		chunks []string
		want   string
	}{
		{"exact fit", []string{aligned}, aligned},
		{"oldest byte after LF", []string{"old\n" + aligned}, aligned},
		{"oldest byte after CR", []string{"old\r", aligned}, aligned},
		{"oldest byte inside CRLF", []string{"old\r", "\n" + aligned[:limit-1]}, aligned[:limit-1]},
		{"partial line ending in LF", []string{fill, "\n" + line}, line},
		{"partial line ending in CR", []string{fill + "\r" + line}, line},
		{"CRLF across ring and writes", []string{fill[:limit-1] + "\r", "\n" + line}, line},
		{"multiple wraps", []string{fill, fill, fill, "\n" + line}, line},
		{"oversized write", []string{fill + fill + "prefix\r\n" + line}, line},
		{"one long line", []string{"old", fill[:limit-3] + "end"}, "…" + fill[:limit-3] + "end"},
		{"only terminal LF", []string{fill + "\n"}, "…" + fill[1:] + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := testLog(t)
			capture := New(&stdout, &stderr, log, false, nil)
			io.WriteString(capture, "stdout\n")
			for _, chunk := range tc.chunks {
				io.WriteString(stderrWriter{capture}, chunk)
			}
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if !strings.HasSuffix(want, "\n") {
				want += "\n"
			}
			if got := stderr.String(); got != want {
				t.Fatalf("stderr starts with %.40q (%d bytes), want %.40q (%d bytes)", got, len(got), want, len(want))
			}
			if stdout.Len() != 0 || readLog(t, log) != "stdout\n"+strings.Join(tc.chunks, "") {
				t.Fatal("expected quiet stdout and the complete combined log")
			}
		})
	}
}

func TestCaptureLogTail(t *testing.T) {
	long := strings.Repeat("x", 100_000)
	for _, tc := range []struct{ name, input, want string }{
		{"empty", "", ""},
		{"short", "start\r\n\nend", "start\r\n\nend\n"},
		{"exact", strings.Repeat("line\n", 100), strings.Repeat("line\n", 100)},
		{"long", "first error\n" + strings.Repeat("line\n", 101), strings.Repeat("line\n", 100)},
		{"unterminated", "skip\n" + strings.Repeat("line\n", 99) + long, strings.Repeat("line\n", 99) + long + "\n"},
		{"blank lines", "skip\n" + strings.Repeat("\n", 100), strings.Repeat("\n", 100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := testLog(t)
			capture := New(&stdout, &stderr, log, false, nil)
			io.WriteString(capture, tc.input)
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want || readLog(t, log) != tc.input {
				t.Fatalf("unexpected tail: got %d bytes, want %d", stderr.Len(), len(tc.want))
			}
		})
	}
}
