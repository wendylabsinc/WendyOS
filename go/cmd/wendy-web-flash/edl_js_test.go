//go:build js && wasm

package main

import (
	"errors"
	"syscall/js"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/qdl"
)

// qdl retries a Firehose request only when its write reports a timeout.
func TestEDLWriteReportsAStalledTransferAsATimeout(t *testing.T) {
	old := js.Global().Get("flashUSB")
	var reply any
	page := js.FuncOf(func(_ js.Value, _ []js.Value) any {
		return js.Global().Get("Promise").Call("resolve", reply)
	})
	js.Global().Set("flashUSB", page)
	t.Cleanup(func() {
		js.Global().Set("flashUSB", old)
		page.Release()
	})
	reply = false
	if n, err := (edlPipe{}).Write([]byte("<configure/>"), time.Second); n != 0 || !errors.Is(err, qdl.ErrTimeout) {
		t.Fatalf("stalled write returned %d, %v", n, err)
	}
	reply = true
	if n, err := (edlPipe{}).Write([]byte("<configure/>"), time.Second); n != 12 || err != nil {
		t.Fatalf("accepted write returned %d, %v", n, err)
	}
	// The page answers a write that went out with no value.
	reply = nil
	if n, err := (edlPipe{}).Write([]byte("<configure/>"), time.Second); n != 12 || err != nil {
		t.Fatalf("write without a reply value returned %d, %v", n, err)
	}
}
