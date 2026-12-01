package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/ipcam"
)

func TestCameraShareAllocationRetriesOnlySafeNumberCollisions(t *testing.T) {
	h := newCSHarness(t)
	h.loop.shareFailures = map[int]error{255: ipcam.ErrLoopbackNumberUnavailable, 254: ipcam.ErrLoopbackNumberUnavailable}
	nr, _, reason := h.s.makeShareNode(context.Background(), "native preview")
	if reason != "" || nr != 253 {
		t.Fatalf("nr %d %s", nr, reason)
	}
	calls := h.loop.shareCalls()
	if len(calls) != 3 || calls[0].nr != 255 || calls[1].nr != 254 || calls[2].nr != 253 {
		t.Fatalf("attempts=%v", calls)
	}
	if len(h.loop.removedAux()) != 0 {
		t.Fatal("removed a preexisting or requested node")
	}
	h.s.shares.mu.Lock()
	defer h.s.shares.mu.Unlock()
	if len(h.s.shares.pending) != 1 || !h.s.shares.pending[253] {
		t.Fatalf("pending=%v", h.s.shares.pending)
	}
}

func TestCameraShareAllocationStopsOnCleanupFailure(t *testing.T) {
	h := newCSHarness(t)
	h.loop.shareFailures = map[int]error{255: errors.New("created actual 2; cleanup failed: busy")}
	_, _, reason := h.s.makeShareNode(context.Background(), "native preview")
	if !strings.Contains(reason, "cleanup failed") || len(h.loop.shareCalls()) != 1 || len(h.loop.removedAux()) != 0 {
		t.Fatalf("unsafe retry/cleanup: %s", reason)
	}
	h.s.shares.mu.Lock()
	defer h.s.shares.mu.Unlock()
	if len(h.s.shares.pending) != 0 {
		t.Fatal("failed allocation kept pending reservation")
	}
}

func TestCameraShareAllocationBoundedAndCancelable(t *testing.T) {
	for _, cancelAfterFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "exhausted", true: "canceled"}[cancelAfterFirst], func(t *testing.T) {
			h := newCSHarness(t)
			h.loop.shareErr = ipcam.ErrLoopbackNumberUnavailable
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cancelAfterFirst {
				h.loop.shareAttempt = func(int) { cancel() }
			}
			_, _, reason := h.s.makeShareNode(ctx, "native preview")
			want := ipcam.IDBandEnd - ipcam.IDBandStart + 1
			if cancelAfterFirst {
				want = 1
			}
			calls := h.loop.shareCalls()
			if reason == "" || len(calls) != want {
				t.Fatalf("attempts=%d reason=%s", len(calls), reason)
			}
			seen := map[int]bool{}
			for _, call := range calls {
				if seen[call.nr] || call.nr < ipcam.IDBandStart || call.nr > ipcam.IDBandEnd {
					t.Fatalf("invalid retry %v", calls)
				}
				seen[call.nr] = true
			}
			if len(h.loop.removedAux()) != 0 {
				t.Fatal("removed unrelated node")
			}
			h.s.shares.mu.Lock()
			defer h.s.shares.mu.Unlock()
			if len(h.s.shares.pending) != 0 {
				t.Fatal("exhaustion kept reservation")
			}
		})
	}
}
