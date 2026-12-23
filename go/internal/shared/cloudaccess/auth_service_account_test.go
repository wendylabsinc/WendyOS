package cloudaccess

import (
	"context"
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRegisterServiceAccount(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	kid, err := OperatorJWKThumbprint(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, binding, realm, subject, wantErr string
	}{
		{"registered", kid, "/realm", "service", ""},
		{"wrong key", "other", "/realm", "service", "not bound"},
		{"wrong issuer", kid, "/other", "service", "issuer"},
		{"missing subject", kid, "/realm", "", "no sub claim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/realm/service-accounts/enroll" || r.Header.Get("Content-Type") != "application/json" {
					t.Error("unexpected registration request")
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body) != 3 || string(body["enrollment_secret"]) != `"fixture"` || body["public_jwk"] == nil || body["pop"] == nil {
					t.Error("unexpected enrollment fields")
				}
				claims := map[string]any{"iss": "http://" + r.Host + tc.realm, "cnf": map[string]string{"jkt": tc.binding}}
				if tc.subject != "" {
					claims["sub"] = tc.subject
				}
				payload, err := json.Marshal(claims)
				if err != nil {
					t.Error(err)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "e30." + Base64URL(payload) + ".sig"})
			}))
			defer server.Close()
			issuer := server.URL + "/realm"
			got, err := RegisterServiceAccount(t.Context(), key, issuer+"/", "fixture")
			if calls.Load() != 1 {
				t.Fatalf("registration calls = %d, want one", calls.Load())
			}
			if tc.wantErr != "" {
				if got != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected rejection containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || got == nil || got.Issuer != issuer || got.Subject != tc.subject {
				t.Fatalf("unexpected identity %v, err %v", got, err)
			}
		})
	}
}

func TestRegisterServiceAccountRequiresSigner(t *testing.T) {
	if got, err := RegisterServiceAccount(t.Context(), nil, "", "fixture"); err == nil || got != nil {
		t.Fatal("expected rejection without a signer")
	}
}

func TestRegisterServiceAccountCanceled(t *testing.T) {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("spent a secret after cancellation") }))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := RegisterServiceAccount(ctx, key, server.URL, "fixture")
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}
