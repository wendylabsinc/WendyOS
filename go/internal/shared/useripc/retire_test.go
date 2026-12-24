//go:build darwin || linux

package useripc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
)

func TestRetireStaleLoopbackIdentities(t *testing.T) {
	profile := t.TempDir()
	if err := RetireStaleLoopbackIdentities(profile); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profile, "sessions")
	if err := EnsureDirectory(dir); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	legacy, err := json.Marshal(loopbackIdentity{Address: "127.0.0.1:12345", Certificate: []byte("certificate"), Key: []byte("private")})
	if err != nil {
		t.Fatal(err)
	}
	dead := write("0123456789abcdef0123.sock", legacy)
	live := write("abcde0123456789fffff.sock", legacy)
	other := write("other.sock", legacy)
	sealed := write("22222222222222222222.sock", []byte("opaque"))
	metadata := write("33333333333333333333.sock", []byte("{}"))
	release, err := flock.Acquire(live+".lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err = RetireStaleLoopbackIdentities(profile); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("stale identity was retained: %v", err)
	}
	for _, path := range []string{live, other, sealed, metadata, live + ".lock"} {
		if _, err = os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	release()
	if err = RetireStaleLoopbackIdentities(profile); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(live); !os.IsNotExist(err) {
		t.Fatalf("expired listener was retained: %v", err)
	}
}
