//go:build linux

package devcover

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// mainThreadHelperEnv runs the test binary as a helper that covers from its
// main thread: "pid\nsrc\ndst".
const mainThreadHelperEnv = "DEVCOVER_MAIN_THREAD_HELPER"

func init() {
	if os.Getenv(mainThreadHelperEnv) != "" {
		runtime.LockOSThread() // so the helper starts on the main thread
	}
}

func TestMain(m *testing.M) {
	if arg := os.Getenv(mainThreadHelperEnv); arg != "" {
		os.Exit(coverFromMainThread(arg))
	}
	os.Exit(m.Run())
}

// coverFromMainThread leaves the main thread free when Cover starts its
// goroutine: with one P that goroutine runs on the main thread as soon as
// Cover blocks, unless the scheduler moved the caller off it first. Spinning
// first slows sysmon to its 10ms tick, so Cover's syscalls are not taken from
// it, and the helper runs without async preemption, which the spin would
// otherwise trigger. It reports whether /proc/self, which follows the main
// thread, still shows the helper's own mount namespace afterwards.
func coverFromMainThread(arg string) int {
	f := strings.SplitN(arg, "\n", 3)
	if len(f) != 3 {
		fmt.Println("bad helper argument:", arg)
		return 2
	}
	pid, err := strconv.ParseUint(f[0], 10, 32)
	if err != nil {
		fmt.Println(err)
		return 2
	}
	own, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		fmt.Println(err)
		return 2
	}
	ns, err := Open(uint32(pid))
	if err != nil {
		fmt.Println(err)
		return 2
	}
	runtime.GOMAXPROCS(1)
	for start := time.Now(); time.Since(start) < 50*time.Millisecond; {
	}
	runtime.UnlockOSThread()
	if unix.Gettid() != unix.Getpid() {
		fmt.Println("the helper is not on the main thread")
		return 2
	}
	if err := Cover(ns, f[1], f[2], 5*time.Second); err != nil {
		fmt.Println("Cover:", err)
		return 1
	}
	if now, _ := os.Readlink("/proc/self/ns/mnt"); now != own {
		fmt.Printf("the main thread was left in the target's mount namespace: /proc/self/ns/mnt is %s, was %s\n", now, own)
		return 1
	}
	return 0
}

// The main thread cannot exit, so a cover made on it would leave the agent's
// /proc/self in the container's mount namespace for good.
func TestCover_MainThreadNeverEntersTargetNamespace(t *testing.T) {
	pid := startNamespace(t)
	dir := t.TempDir()
	src := writeFile(t, dir, "src", "share")
	dst := writeFile(t, dir, "dst", "real")

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GODEBUG=asyncpreemptoff=1",
		mainThreadHelperEnv+"="+strconv.FormatUint(uint64(pid), 10)+"\n"+src+"\n"+dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	if got := readIn(t, pid, dst); got != "share" {
		t.Fatalf("inside the container %s reads %q, want %q", dst, got, "share")
	}
}
