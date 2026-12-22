//go:build darwin || linux || windows

package processoutput

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

func TestCaptureStarted(t *testing.T) {
	log := testLog(t)
	capture := New(io.Discard, io.Discard, log, false, nil)
	capture.StartStep("Building native app...")
	io.WriteString(capture, "Preparing command\n")
	if capture.Started() {
		t.Fatal("a heading or status message counted as a subprocess")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if err := capture.Run(t.Context(), exec.CommandContext(t.Context(), missing)); err == nil || capture.Started() {
		t.Fatalf("failed launch: err = %v, started = %t", err, capture.Started())
	}
	// A command counts even if writing its output to the log fails.
	log.Close()
	if err := capture.Run(t.Context(), exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")); err != nil {
		t.Fatal(err)
	}
	if !capture.Started() {
		t.Fatal("did not record the subprocess")
	}
	if err := capture.Run(t.Context(), exec.CommandContext(t.Context(), missing)); err == nil || !capture.Started() {
		t.Fatalf("failed retry: err = %v, started = %t", err, capture.Started())
	}
	if err := capture.Finish(false); err == nil {
		t.Fatal("lost the log error")
	}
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
				want = ""
			} else if size > limit {
				want = "…" + msg[size-limit:] + "\n"
			}
			want += "\n" // Separate diagnostics from the full log hint.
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
			want += "\n"
			if got := stderr.String(); got != want {
				t.Fatalf("stderr starts with %.40q (%d bytes), want %.40q (%d bytes)", got, len(got), want, len(want))
			}
			if stdout.Len() != 0 || readLog(t, log) != "stdout\n"+strings.Join(tc.chunks, "") {
				t.Fatal("expected quiet stdout and the complete combined log")
			}
		})
	}
}

func TestCaptureBuildErrors(t *testing.T) {
	const diagnostic = "/build/main/wendy_main.c:1:2: error: #error \"Intentional failure\"\n" +
		"    1 | #error \"Intentional failure\"\n" +
		"      |  ^~~~~\n"
	const generic = "Error executing CLI: Command failed to execute\n"
	const heading = "\nerrors found in the log:\n"
	const cmake = "CMake Error at CMakeLists.txt:42 (message):\n  Missing component\n\n" +
		"Call Stack (most recent call first):\n  main/CMakeLists.txt:12 (include)\n"
	const linker = "/tools/riscv32-esp-elf-ld: main.c.obj:(.text+0x4): undefined reference to `foo'\n" +
		"main.c.obj: multiple definition of `bar'\nother.c.obj: first defined here\n" +
		"ld: cannot find -lmissing: No such file or directory\n" +
		"ld: wendy.elf section .data will not fit in region dram\nld: region dram overflowed by 12 bytes\n" +
		"ld.lld: error: undefined symbol: setup\n>>> referenced by main.c:12\n"
	const clang = "C:\\src\\main.c:3: fatal error: missing header\n#include <foo.h>\n         ^~~~~~~\n"
	const noise = "[1/2] Building error.c.obj\nmain.c:2:1: warning: unrelated\nFAILED: foo\n" +
		"CMake Warning at CMakeLists.txt:15 (message):\n  Error checking dependencies\nninja: build stopped: subcommand failed.\n"
	build := func(after int) string {
		return noise + "cc " + strings.Repeat("-Ipath ", 15000) + "\n" + diagnostic + strings.Repeat("progress\n", after)
	}
	for _, tc := range []struct{ name, out, errOut, want string }{
		{"empty", "", "", "\n"},
		{"no match", noise, "", "\n"},
		{"generic only", noise, generic, generic + "\n"},
		{"early compiler error", build(172), generic, generic + heading + diagnostic + "\n"},
		{"late compiler error", build(18), "", heading + diagnostic + "\n"},
		{"repeat stderr", "", diagnostic, diagnostic + heading + diagnostic + "\n"},
		{"carriage returns", "progress\rmain.c:3: error: bad\rprogress", "", heading + "main.c:3: error: bad\n\n"},
		{"repeat in log", diagnostic + diagnostic, "", heading + diagnostic + diagnostic + "\n"},
		{"all in order", clang + noise + linker + cmake + "\n" + noise, "", heading + clang + linker + cmake + "\n"},
		{"color and CRLF", "foo.c:2: \x1b[31merror:\x1b[0m bad\r\n    2 | ?\r\n      | ^", "",
			heading + "foo.c:2: error: bad\n    2 | ?\n      | ^\n\n"},
		{"no source", "a.c:1: error: one\nb.c:2: error: two\n" + noise, "", heading + "a.c:1: error: one\nb.c:2: error: two\n\n"},
		{"cmake forms", "CMake Error in src:\n  bad\n\nCMake Error: invalid path", "",
			heading + "CMake Error in src:\n  bad\nCMake Error: invalid path\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := testLog(t)
			capture := New(&stdout, &stderr, log, false, nil)
			io.WriteString(capture, tc.out)
			io.WriteString(stderrWriter{capture}, tc.errOut)
			if err := capture.Finish(true); err != nil {
				t.Fatal(err)
			}
			if stdout.Len() != 0 || stderr.String() != tc.want || readLog(t, log) != tc.out+tc.errOut {
				t.Fatalf("stdout = %q, stderr = %.600q, want %q", stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}
