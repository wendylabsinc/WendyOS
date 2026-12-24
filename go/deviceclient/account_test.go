package deviceclient_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
)

const callback = "https://orchard.example/auth/callback"

func deployment() deviceclient.Settings {
	return deviceclient.Settings{
		AuthBase: "https://auth.example", ClientID: "orchard", IdentityResource: "https://pki.example/identity", IdentityEndpoint: "https://identity.pki.example/v1/identity/certificate", CloudResource: "https://cloud.example/api", CloudGRPC: "api.example:443", RelayIssuer: "https://api.example"}
}
func TestAccountIsolatedSignIn(t *testing.T) {
	ctx := t.Context()
	if _, err := deviceclient.NewAccount(deviceclient.Settings{}, nil); !errors.Is(err, deviceclient.ErrInvalid) {
		t.Fatal("accepted unknown deployment")
	}
	a, err := deviceclient.NewAccount(deployment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Restore(ctx); !errors.Is(err, deviceclient.ErrSignIn) {
		t.Fatal(err)
	}
	if _, err = a.Client(ctx); !errors.Is(err, deviceclient.ErrSignIn) {
		t.Fatal(err)
	}
	for _, redirect := range []string{"http://localhost:5173/auth/callback", "https://orchard.example/wrong"} {
		if _, err = a.Begin(ctx, "", redirect); !errors.Is(err, deviceclient.ErrInvalid) {
			t.Fatalf("redirect %s: %v", redirect, err)
		}
	}
	for _, bad := range []string{"https://untrusted.example/auth/callback?state=abc&code=x&iss=y", callback + "?state=abc&code=x&code=y&iss=z", callback + "?state=abc&code=x&iss=y", callback + "?state=abc&error=denied"} {
		start, err := a.Begin(ctx, "", callback)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(start)
		if err != nil || u.Host != "auth.example" || u.Query().Get("client_id") != "orchard" || u.Query().Get("redirect_uri") != callback || u.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("authorization URL missing configured endpoint or PKCE")
		}
		if _, err := a.Begin(ctx, "", callback); err == nil {
			t.Fatal("allowed overlapping attempts")
		}
		bad = strings.Replace(bad, "state=abc", "state="+url.QueryEscape(u.Query().Get("state")), 1)
		if _, err := a.Complete(ctx, bad); !errors.Is(err, deviceclient.ErrInvalid) {
			t.Fatalf("invalid callback: %v", err)
		}
		if _, err := a.Complete(ctx, bad); !errors.Is(err, context.Canceled) {
			t.Fatal("request not consumed")
		}
	}
	if _, err := a.Begin(ctx, "", callback); err != nil {
		t.Fatal(err)
	}
	a.Cancel()
	if _, err := a.Complete(ctx, callback); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	_, err = a.SignIn(cancelled, "", callback, func(context.Context, string) (string, error) { cancel(); return callback, nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := a.Begin(ctx, "", callback); err != nil {
		t.Fatal(err)
	}
	if err := a.SignOut(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Complete(ctx, callback); !errors.Is(err, context.Canceled) {
		t.Fatal("late callback accepted")
	}
}

type failingStore struct{ err error }

func (s failingStore) Load() ([]byte, error) { return nil, s.err }
func (s failingStore) Save([]byte) error     { return s.err }
func (s failingStore) Clear() error          { return s.err }
func TestStorageFailureIsNotSignIn(t *testing.T) {
	failure := errors.New("vault unavailable")
	account, err := deviceclient.NewAccount(deployment(), failingStore{failure})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = account.Restore(t.Context()); !errors.Is(err, failure) || !errors.Is(err, deviceclient.ErrStorage) || errors.Is(err, deviceclient.ErrSignIn) {
		t.Fatal(err)
	}
	if err = account.SignOut(t.Context()); !errors.Is(err, failure) || !errors.Is(err, deviceclient.ErrStorage) {
		t.Fatal(err)
	}
}

func TestAccountAssetsWithoutLogin(t *testing.T) {
	a, err := deviceclient.NewAccount(deployment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Assets(t.Context(), true); !errors.Is(err, deviceclient.ErrSignIn) {
		t.Fatalf("expected sign-in, got %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.Assets(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestDelayedBrowserCancelDoesNotDiscardNewAttempt(t *testing.T) {
	a, err := deviceclient.NewAccount(deployment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, oldCancel, err := a.BeginAttempt(t.Context(), "", callback)
	if err != nil {
		t.Fatal(err)
	}
	oldCancel()
	_, newCancel, err := a.BeginAttempt(t.Context(), "", callback)
	if err != nil {
		t.Fatal(err)
	}
	oldCancel()
	if _, err := a.Begin(t.Context(), "", callback); err == nil {
		t.Fatal("late cancellation discarded active attempt")
	}
	newCancel()
	if _, err := a.Begin(t.Context(), "", callback); err != nil {
		t.Fatal(err)
	}
	a.Cancel()
}

func TestDelayedBrowserCallbackDoesNotDiscardNewAttempt(t *testing.T) {
	a, err := deviceclient.NewAccount(deployment(), nil)
	if err != nil {
		t.Fatal(err)
	}
	begin := func() (string, func()) {
		t.Helper()
		start, cancel, err := a.BeginAttempt(t.Context(), "", callback)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(start)
		if err != nil {
			t.Fatal(err)
		}
		// A matching state reaches issuer validation without making a network call.
		return callback + "?code=x&iss=invalid&state=" + url.QueryEscape(u.Query().Get("state")), cancel
	}
	old, cancel := begin()
	cancel()
	current, stop := begin()
	defer stop()
	if _, err := a.Complete(t.Context(), old); !errors.Is(err, deviceclient.ErrInvalid) {
		t.Fatalf("stale callback: %v", err)
	}
	if _, err := a.Complete(t.Context(), current); !errors.Is(err, deviceclient.ErrInvalid) || !strings.Contains(err.Error(), "realm") {
		t.Fatalf("current callback failed to reach issuer validation: %v", err)
	}
	if _, err := a.Complete(t.Context(), current); !errors.Is(err, context.Canceled) {
		t.Fatalf("current callback replay: %v", err)
	}
}

type lockedLoginStore struct {
	reads  int
	record []byte
}

func (s *lockedLoginStore) Load() ([]byte, error) {
	s.reads++
	if s.record == nil {
		return nil, errors.New("locked")
	}
	return s.record, nil
}
func (*lockedLoginStore) Save([]byte) error { panic("unexpected save") }
func (*lockedLoginStore) Clear() error      { panic("unexpected clear") }

func TestBrowserBeforeUnlock(t *testing.T) {
	ctx := t.Context()
	for _, record := range [][]byte{nil, {1}, []byte(`{"version":3}`)} {
		store := &lockedLoginStore{}
		a, err := deviceclient.NewAccount(deployment(), store)
		if err != nil {
			t.Fatal(err)
		}
		start, id, err := a.BeginLoginBeforeUnlock(ctx, "", callback)
		if err != nil || store.reads != 0 {
			t.Fatalf("premature vault access: reads=%d, err=%v", store.reads, err)
		}
		u, err := url.Parse(start)
		if err != nil {
			t.Fatal(err)
		}
		result := callback + "?state=" + url.QueryEscape(u.Query().Get("state")) + "&code=example&iss=https://auth.example/realms/test"
		store.record = record
		if _, err := a.CompleteLogin(ctx, id, result); !errors.Is(err, deviceclient.ErrStorage) || store.reads != 1 {
			t.Fatalf("expected slot validation, got %v (%d reads)", err, store.reads)
		}
		if _, err := a.CompleteLogin(ctx, id, result); err == nil || store.reads != 1 {
			t.Fatal("replayed callback")
		}
		if _, _, err := a.BeginLogin(ctx, "", callback); !errors.Is(err, deviceclient.ErrStorage) {
			t.Fatalf("ordinary login skipped slot check: %v", err)
		}
	}
}
