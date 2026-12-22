package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/viewer"
)

func TestCancellationOwnsLateResult(t *testing.T) {
	raw := []byte(`{"op":"connect"}`)
	id := start()
	cancel(id)
	if r := run(id, raw); r.Error != "closed" {
		t.Fatal("cancelled call executed")
	}

	original := connect
	t.Cleanup(func() { connect = original })
	entered := make(chan struct{})
	var released atomic.Int32
	connect = func(ctx context.Context, _ json.RawMessage, _, _ string) (*viewer.Device, error) {
		close(entered)
		<-ctx.Done()
		return viewer.New(nil, func() { released.Add(1) }), nil
	}
	id = start()
	result := make(chan reply, 1)
	go func() { result <- run(id, raw) }()
	<-entered
	if r := run(id, raw); r.Error != "closed" {
		t.Fatal("duplicate run accepted")
	}
	cancel(id)
	cancel(id)
	if r := <-result; r.Error != "closed" || r.Handle != 0 || released.Load() != 1 {
		t.Fatal("cancelled call leaked a late device")
	}
}

var deployment = deviceclient.Settings{
	AuthBase: "https://auth.example", ClientID: "orchard",
	IdentityResource: "https://pki.example/identity",
	IdentityEndpoint: "https://identity.pki.example/v1/identity/certificate",
	CloudResource:    "https://cloud.example/api", CloudGRPC: "api.example:443",
	RelayIssuer: "https://api.example",
}

type loadStore struct {
	deviceclient.CredentialStore
	load func() ([]byte, error)
}

func (s loadStore) Load() ([]byte, error) { return s.load() }

func TestStoreOutlivesPendingCalls(t *testing.T) {
	entered, finish := make(chan struct{}), make(chan struct{})
	store := loadStore{load: func() ([]byte, error) {
		close(entered)
		<-finish
		return nil, nil
	}}
	var releases atomic.Int32
	release := func() { releases.Add(1) }
	if r := newAccount(deviceclient.Settings{}, store, release); r.Error != "invalid" || releases.Load() != 1 {
		t.Fatal("rejected account did not release its store")
	}
	h := newAccount(deployment, store, release).Handle
	if h == 0 {
		t.Fatal("valid account rejected")
	}
	result := make(chan reply, 1)
	go func() { result <- call(t.Context(), request{Op: "restore", Handle: h}) }()
	<-entered
	closeHandle(h)
	closeHandle(h)
	if releases.Load() != 1 {
		t.Fatal("released host object during a callback")
	}
	close(finish)
	if r := <-result; r.Error != "closed" || releases.Load() != 2 {
		t.Fatal("close did not retire pending restore and release store exactly once")
	}
}

func TestAccountControl(t *testing.T) {
	store := loadStore{load: func() ([]byte, error) { return nil, errors.New("store offline") }}
	h := newAccount(deployment, store, func() {}).Handle
	defer closeHandle(h)
	control := func(op string) reply {
		return call(t.Context(), request{Op: op, Handle: h, Redirect: "https://orchard.example/auth/callback"})
	}
	if code := control("restore").Error; code != "storage" {
		t.Fatalf("restore returned %q", code)
	}
	if code := control("assets").Error; code != "signIn" {
		t.Fatalf("assets returned %q", code)
	}
	first := control("begin")
	first.discard()
	second := control("begin")
	if first.URL == "" || second.URL == "" {
		t.Fatal("dropped login prevented retry")
	}
	first.discard()
	if control("begin").URL != "" {
		t.Fatal("late cancellation discarded newer login")
	}
	second.discard()
}
