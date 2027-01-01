package liteusb

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
)

func TestMonitorAllPortsAndRetryIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var all []discovery.SerialPortInfo
		for i := range 80 {
			all = append(all, discovery.SerialPortInfo{Port: fmt.Sprint(i)})
		}

		var mu sync.Mutex
		var ports []discovery.SerialPortInfo
		scans := 0
		var generation, active atomic.Int32
		attempts, stops := map[string]int{}, map[string]int{}
		setPorts := func(next []discovery.SerialPortInfo) {
			mu.Lock()
			defer mu.Unlock()
			ports = slices.Clone(next)
		}
		list := func() ([]discovery.SerialPortInfo, error) {
			mu.Lock()
			defer mu.Unlock()
			scans++
			return slices.Clone(ports), nil
		}
		observe := func(elapsed time.Duration) (int, map[string]int, map[string]int) {
			time.Sleep(elapsed)
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return scans, maps.Clone(attempts), maps.Clone(stops)
		}
		connect := func(ctx context.Context, path string) error {
			mu.Lock()
			attempts[path]++
			attemptsForPort := attempts[path]
			mu.Unlock()
			if path == "3" && attemptsForPort == 1 {
				return &parkedBoard{errors.New("unenrolled"), func() bool { return false }}
			}
			if path == "0" {
				return errors.New("busy")
			}
			<-ctx.Done()
			mu.Lock()
			stops[path]++
			mu.Unlock()
			return ctx.Err()
		}

		setPorts(append(slices.Clone(all), all[1], discovery.SerialPortInfo{Port: "uart", Transport: discovery.SerialTransportUARTBridge}))
		done := make(chan struct{})
		go func() {
			defer close(done)
			run(ctx, list, 5*time.Second, 30*time.Second, Options{ProbeActive: func(start bool) {
				if start {
					active.Add(1)
				} else {
					active.Add(-1)
				}
			}, ConnectAttempt: func() string { return fmt.Sprint(generation.Load()) }}, connect, func(error) {})
		}()
		_, tried, _ := observe(0)
		if active.Load() != 78 {
			t.Fatalf("active probes including live links: %d", active.Load())
		}
		if len(tried) != 80 || tried["1"] != 1 || tried["uart"] != 0 {
			t.Fatalf("initial native ports: %v", tried)
		}
		n, tried, _ := observe(25 * time.Second)
		if n != 6 || tried["0"] != 1 || tried["1"] != 1 {
			t.Fatalf("scan cadence or busy retry: %d, %v", n, tried)
		}
		setPorts(all[2:])
		_, _, stopped := observe(10 * time.Second)
		if stopped["1"] != 1 || stopped["2"] != 0 {
			t.Fatalf("removed port still owned or another port stopped: %v", stopped)
		}
		setPorts(all)
		_, tried, _ = observe(5 * time.Second)
		if tried["1"] != 2 || tried["2"] != 1 {
			t.Fatalf("reattachment: %v", tried)
		}
		if tried["3"] != 1 {
			t.Fatal("unenrolled board retried before one minute")
		}
		before := tried["0"]
		_, tried, _ = observe(29 * time.Second)
		if tried["0"] != before {
			t.Fatal("busy port retried early")
		}
		_, tried, _ = observe(time.Second)
		if tried["3"] != 1 {
			t.Fatal("parked board retried on a timer")
		}
		if tried["0"] != before+1 {
			t.Fatal("busy port not retried after 30 seconds")
		}
		generation.Add(1)
		_, tried, _ = observe(10 * time.Second)
		if tried["3"] != 2 || tried["2"] != 1 {
			t.Fatal("explicit reconnect did not retry only the parked board", tried)
		}
		cancel()
		<-done
		if active.Load() != 0 {
			t.Fatalf("active probes after shutdown: %d", active.Load())
		}
		_, _, stopped = observe(0)
		if stopped["1"] != 2 || stopped["2"] != 1 {
			t.Fatal("workers not joined", stopped)
		}
	})
}

func TestSilentPortRetriesOncePerAttachmentOrRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var attempts, failures, boardGeneration, connectGeneration atomic.Int32
		probe := func(context.Context, string) error {
			if attempts.Add(1) == 2 {
				return errors.New("transient port error")
			}
			seen := boardGeneration.Load()
			return &parkedBoard{liteclient.ErrNoHandshakeResponse, func() bool { return boardGeneration.Load() != seen }}
		}
		go monitorPort(ctx, "tty", 5*time.Second, 30*time.Second, func() string { return fmt.Sprint(connectGeneration.Load()) }, probe, func(error) { failures.Add(1) })
		check := func(wait time.Duration, want int32) {
			t.Helper()
			time.Sleep(wait)
			synctest.Wait()
			if got := attempts.Load(); got != want {
				t.Fatalf("got %d attempts, want %d", got, want)
			}
		}
		check(0, 1)
		check(29*time.Second, 1)
		check(time.Second, 2)
		check(30*time.Second, 3)
		check(30*time.Second, 4)
		check(3*time.Minute, 4)
		connectGeneration.Add(1)
		check(5*time.Second, 5)
		check(30*time.Second, 6)
		check(time.Minute, 6)
		boardGeneration.Add(1)
		check(5*time.Second, 7)
		check(30*time.Second, 8)
		check(time.Minute, 8)
		if got := failures.Load(); got != 1 {
			t.Fatalf("reported %d failures, want only the transient I/O error", got)
		}
	})
}
