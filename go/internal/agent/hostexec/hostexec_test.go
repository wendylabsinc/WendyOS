//go:build unix

package hostexec

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestShellFromPasswd(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "passwd")
	content := "daemon:x:1:1:daemon:/usr/sbin:/usr/sbin/nologin\n" +
		"root:x:0:0:root:/root:/bin/bash\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := shellFromPasswd(p, "root"); got != "/bin/bash" {
		t.Fatalf("shellFromPasswd = %q; want /bin/bash", got)
	}
	if got := shellFromPasswd(p, "missing"); got != "" {
		t.Fatalf("shellFromPasswd(missing) = %q; want empty", got)
	}
}

func TestRun_EchoesAndReturnsExit(t *testing.T) {
	stdinR, stdinW := io.Pipe()
	var out strings.Builder
	resize := make(chan [2]uint32, 1)
	resize <- [2]uint32{24, 80}

	done := make(chan int, 1)
	go func() {
		code, err := New().Run(context.Background(),
			[]string{"/bin/sh", "-c", "printf hello; exit 3"},
			stdinR, &out, resize)
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- code
	}()

	// The command ignores stdin and exits on its own; close stdin so the
	// spawner's stdin copy goroutine also unwinds, then close resize.
	_ = stdinW.Close()
	close(resize)

	select {
	case code := <-done:
		if code != 3 {
			t.Fatalf("exit code = %d; want 3", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return in time")
	}
	if !strings.Contains(out.String(), "hello") {
		t.Fatalf("stdout = %q; want to contain hello", out.String())
	}
}

// When ctx ends, Run returns even though a background job that ignores the
// hangup still holds the PTY, and that job is killed.
func TestRun_CancelEndsBackgroundJobs(t *testing.T) {
	stdinR, _ := io.Pipe()
	defer stdinR.Close()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = New().Run(ctx, []string{"/bin/sh", "-c", "trap '' HUP; sleep 60 & echo $!; wait"}, stdinR, outW, nil)
	}()
	var pid int
	if _, err := fmt.Fscan(outR, &pid); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, outR) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after ctx ended while a background job held the PTY")
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil && !isZombie(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("background job %d still runs after ctx ended", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// isZombie reports a process that has exited but is not yet reaped; off Linux
// it reports false.
func isZombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(b), ") ")
	return strings.HasPrefix(rest, "Z")
}
