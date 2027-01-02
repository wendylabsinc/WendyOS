package project_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/wendylabsinc/wendy/go/project"
)

func TestEditValidationAndConflict(t *testing.T) {
	p := filepath.Join(t.TempDir(), "wendy.json")
	before := []byte(`{"appId":"sh.wendy.viewer","future":9007199254740993}`)
	if err := os.WriteFile(p, before, 0600); err != nil {
		t.Fatal(err)
	}
	initial, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && initial.Mode().Perm() != 0600 {
		t.Fatalf("expected private manifest, got %v", initial.Mode())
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
	if err != nil || info.Mode().Perm() != initial.Mode().Perm() {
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

func TestCreatePreservesDanglingSymlink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wendy.json")
	if err := os.Symlink("missing", path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	_, err := project.Edit(path, false, func(doc project.Object) error {
		doc["appId"] = "sh.wendy.viewer"
		return nil
	})
	if !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected create conflict, got %v", err)
	}
	if target, err := os.Readlink(path); err != nil || target != "missing" {
		t.Fatalf("link changed: %q, %v", target, err)
	}
}

func TestConcurrentManifestCreation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wendy.json")
	type result struct {
		id  string
		err error
	}
	results := make(chan result, 2)
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	for _, id := range []string{"sh.wendy.first", "sh.wendy.second"} {
		go func() {
			ready <- struct{}{}
			<-start
			_, err := project.Save(path, project.Object{"appId": id}, nil, 0600, false)
			results <- result{id, err}
		}()
	}
	<-ready
	<-ready
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, os.ErrExist) {
		t.Fatalf("expected one success and one conflict, got %v and %v", winner.err, loser.err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := project.Parse(data)
	if err != nil || doc["appId"] != winner.id {
		t.Fatalf("winner's manifest not preserved: %s, %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected directory contents: %v, %v", entries, err)
	}
}
