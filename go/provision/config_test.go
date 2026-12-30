package provision_test

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/provision"
)

type target func(string, []byte, os.FileMode) error

func (t target) WriteFile(name string, data []byte, mode os.FileMode) error {
	return t(name, data, mode)
}

func TestProvision(t *testing.T) {
	cfg := provision.Config{Agent: []byte("agent"), Local: true, OwnerKeys: []byte("keys"), Enrollment: []byte("enrol"), Name: "camera"}
	now := time.Unix(1700000000, 0)
	seen := map[string]os.FileMode{}
	sink := target(func(name string, data []byte, mode os.FileMode) error {
		seen[name] = mode
		if name == "clock_floor" && int64(binary.BigEndian.Uint64(data)) != now.Unix() {
			t.Error("clock floor")
		}
		return nil
	})
	if err := provision.Write(t.Context(), sink, cfg, now); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 6 || seen["wendy-agent.local"] != 0644 || seen["trusted-keys.json"] != 0600 || seen["acme-enrollment.json"] != 0600 || seen["wendy-agent"] != 0755 || seen["clock_floor"] != 0644 {
		t.Fatal(seen)
	}
	clear(seen)
	cfg.Name = "unsafe\nname"
	if err := provision.Write(t.Context(), sink, cfg, now); err == nil || len(seen) != 0 {
		t.Fatal("invalid input modified target")
	}
	cfg.Name = "camera"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := provision.Write(ctx, target(func(name string, data []byte, mode os.FileMode) error {
		cancel()
		return sink(name, data, mode)
	}), cfg, now)
	if !errors.Is(err, context.Canceled) || len(seen) != 1 {
		t.Fatalf("%v %v", err, seen)
	}
}
