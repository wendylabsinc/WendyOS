//go:build viewerfixture

package main

import (
	"bytes"
	"testing"
)

func TestViewerContract(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0xff, 0, 0x80}
	device := call(request{Op: "connect", Tenant: "fixture", Login: frame}).Handle
	defer call(request{Op: "close", Handle: device})
	if len(call(request{Op: "list", Handle: device}).Cameras) != 3 {
		t.Fatal("missing inventory")
	}
	open := func(id string) int64 {
		h := call(request{Op: "open", Handle: device, ID: id}).Handle
		t.Cleanup(func() { call(request{Op: "close", Handle: h}) })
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
	check(b, "")
	call(request{Op: "close", Handle: a})
	check(a, "closed")
	check(b, "")
	loss := open("loss")
	check(loss, "")
	check(loss, "disconnected")
	check(open("auth"), "signIn")
	check(open("front"), "")
}
