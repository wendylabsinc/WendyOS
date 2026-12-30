package bridge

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
	storeErr := errors.New("store offline")
	store := loadStore{load: func() ([]byte, error) { return nil, storeErr }}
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
	if code := control("begin").Error; code != "storage" {
		t.Fatalf("login without access to the credential slot returned %q", code)
	}
	storeErr = nil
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

func TestEncodedBrowserAttemptOwnership(t *testing.T) {
	h := newAccount(deployment, nil, func() {}).Handle
	defer closeHandle(h)
	control := func(op, attempt string) reply {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"op": op, "handle": h, "attempt": attempt, "redirect": "https://orchard.example/auth/callback", "callback": "https://orchard.example/auth/callback?error=access_denied"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(run(start(), raw))
		if err != nil {
			t.Fatal(err)
		}
		var response reply
		if err := json.Unmarshal(data, &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	a := control("begin", "")
	if a.URL == "" || a.Attempt == "" || control("cancelLogin", a.Attempt).Error != "" {
		t.Fatal("first login could not be dismissed")
	}
	b := control("begin", "")
	if b.URL == "" || b.Attempt == "" || b.Attempt == a.Attempt {
		t.Fatal("missing or reused attempt ID")
	}
	for _, op := range []string{"cancelLogin", "complete"} {
		if got := control(op, "").Error; got != "invalid" {
			t.Fatalf("%s without attempt = %q", op, got)
		}
	}
	if got := control("cancelLogin", a.Attempt).Error; got != "" {
		t.Fatal(got)
	}
	if got := control("complete", a.Attempt).Error; got != "closed" {
		t.Fatalf("late completion = %q", got)
	}
	// A rejected browser response reaches validation only for the live attempt.
	if got := control("complete", b.Attempt).Error; got != "invalid" {
		t.Fatalf("current completion = %q", got)
	}
	if got := control("complete", b.Attempt).Error; got != "closed" {
		t.Fatalf("replayed completion = %q", got)
	}
}

type recoveryStore struct {
	raw []byte
	err error
}

func (s *recoveryStore) Load() ([]byte, error) { return s.raw, s.err }
func (s *recoveryStore) Save(raw []byte) error { s.raw = raw; return nil }
func (s *recoveryStore) Clear() error          { s.raw = nil; return nil }

func TestCorruptAccountRequiresExplicitSignOut(t *testing.T) {
	store := &recoveryStore{}
	h := newAccount(deployment, store, func() {}).Handle
	defer closeHandle(h)
	control := func(op string) reply {
		return call(t.Context(), request{Op: op, Handle: h, Redirect: "https://orchard.example/auth/callback"})
	}
	for _, raw := range []string{`{"version":3}`, `{"version":3,`, `{"keyReference":"ref",`, `{"version":4}`} {
		store.raw = []byte(raw)
		for _, op := range []string{"restore", "begin", "signOut"} {
			if got := control(op).Error; got != "storage" || string(store.raw) != raw {
				t.Fatalf("%s changed an incompatible slot or returned %q", op, got)
			}
		}
	}
	for _, raw := range []string{`{"version":1,"issuer":`, `{`} {
		store.raw = []byte(raw)
		store.err = errors.New("locked")
		if got := control("signOut").Error; got != "storage" || string(store.raw) != raw {
			t.Fatal("locked slot was not preserved")
		}
		store.err = nil
		if got := control("restore").Error; got != "signIn" {
			t.Fatalf("restore returned %q", got)
		}
		if got := control("begin").Error; got != "storage" || string(store.raw) != raw {
			t.Fatal("implicit recovery discarded the damaged slot")
		}
		if got := control("signOut").Error; got != "" || store.raw != nil {
			t.Fatalf("explicit recovery failed: %q", got)
		}
		login := control("begin")
		login.discard()
		if login.URL == "" {
			t.Fatalf("could not begin after recovery: %q", login.Error)
		}
	}
}
