package project_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/project"
)

func TestEditValidationAndConflict(t *testing.T) {
	p := filepath.Join(t.TempDir(), "wendy.json")
	before := []byte(`{"appId":"sh.wendy.viewer","future":9007199254740993}`)
	if err := os.WriteFile(p, before, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := project.Edit(p, false, func(obj project.Object) error {
		obj["entitlements"] = []any{project.Object{"type": "camera"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(p)
	if err != nil || !bytes.Contains(stored, []byte("9007199254740993")) || !bytes.Contains(stored, []byte("camera")) {
		t.Fatalf("bad edit %s, %v", stored, err)
	}
	info, err := os.Stat(p)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions changed: %v %v", info, err)
	}
	stop := errors.New("cancel")
	if _, err := project.Edit(p, false, func(obj project.Object) error { return stop }); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if _, err := project.Edit(p, false, func(obj project.Object) error { obj["appId"] = "bad id"; return nil }); err == nil {
		t.Fatal("accepted invalid id")
	}
	if _, err := project.Save(p, project.Object{"appId": "other"}, before, 0644, false); err == nil {
		t.Fatal("overwrote edit")
	}
	if now, err := os.ReadFile(p); err != nil || !bytes.Equal(now, stored) {
		t.Fatal("failed edit changed file")
	}
}
func TestChanges(t *testing.T) {
	a, _ := project.Parse([]byte(`{"env":{"KEY":"private"}}`))
	b, _ := project.Parse([]byte(`{"env":{"KEY":"new"},"x/y":null}`))
	diff := project.Changes(a, b, "")
	encoded, _ := json.Marshal(diff)
	if len(diff) != 2 || diff[1].Path != "/x~1y" || bytes.Contains(encoded, []byte("private")) || bytes.Contains(encoded, []byte("new")) {
		t.Fatalf("unexpected diff %s", encoded)
	}
}
