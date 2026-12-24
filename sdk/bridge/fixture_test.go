//go:build viewerfixture

package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestViewerContract(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0xff, 0, 0x80}
	device := call(context.Background(), request{Op: "connect", Tenant: "fixture", Login: frame}).Handle
	defer call(context.Background(), request{Op: "close", Handle: device})
	if len(call(context.Background(), request{Op: "list", Handle: device}).Cameras) != 3 {
		t.Fatal("missing inventory")
	}
	open := func(id string) int64 {
		raw, err := json.Marshal(request{Op: "open", Handle: device, ID: id})
		if err != nil {
			t.Fatal(err)
		}
		op := start()
		h := run(op, raw).Handle
		cancel(op) // A completed setup operation no longer owns the stream.
		t.Cleanup(func() { call(context.Background(), request{Op: "close", Handle: h}) })
		return h
	}
	check := func(h int64, failure string) {
		t.Helper()
		data, code := readChunk(h)
		if code != failure || (code == "" && !bytes.Equal(data, frame)) {
			t.Fatalf("read got %d bytes and %q, expected %q", len(data), code, failure)
		}
	}
	check(device, "invalid")
	a, b := open("front"), open("front")
	check(a, "")
	apps := call(context.Background(), request{Op: "apps", Handle: device})
	if len(apps.Apps) != 1 || apps.Apps[0].ID != "sample" || !apps.Apps[0].Running {
		t.Fatalf("unexpected inventory: %+v", apps)
	}
	for _, op := range []string{"stopApp", "startApp"} {
		if r := call(context.Background(), request{Op: op, Handle: device, ID: apps.Apps[0].ID}); r.Error != "" {
			t.Fatalf("%s: %s", op, r.Error)
		}
		if r := call(context.Background(), request{Op: op, Handle: device}); r.Error == "" {
			t.Fatalf("%s accepted an empty id", op)
		}
	}
	check(a, "")
	check(b, "")
	call(context.Background(), request{Op: "close", Handle: a})
	check(a, "closed")
	check(b, "")
	loss := open("loss")
	check(loss, "")
	check(loss, "disconnected")
	check(open("auth"), "signIn")
	check(open("front"), "")
}

func TestCloseDuringBlockedRead(t *testing.T) {
	ctx := t.Context()
	device := call(ctx, request{Op: "connect", Tenant: "fixture", Asset: "blocked", Login: []byte{1}}).Handle
	defer call(ctx, request{Op: "close", Handle: device})
	open := func() int64 {
		h := call(ctx, request{Op: "open", Handle: device, ID: "front"}).Handle
		t.Cleanup(func() { call(context.Background(), request{Op: "close", Handle: h}) })
		return h
	}
	first, peer := open(), open()
	if _, failure := readChunk(first); failure != "" {
		t.Fatal(failure)
	}
	result := make(chan string, 1)
	go func() { _, failure := readChunk(first); result <- failure }()
	select {
	case code := <-result:
		t.Fatalf("read returned before cancellation: %q", code)
	case <-time.After(100 * time.Millisecond):
	}
	call(ctx, request{Op: "close", Handle: first})
	select {
	case code := <-result:
		if code != "closed" {
			t.Fatalf("expected closed, got %q", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream close failed to interrupt read")
	}
	if data, failure := readChunk(peer); failure != "" || !bytes.Equal(data, []byte{1}) {
		t.Fatalf("peer read %v %q", data, failure)
	}
}
