//go:build js && wasm

package main

import (
	"bytes"
	"os"
	"strings"
	"syscall/js"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/cli/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
)

// The real worker script against Node's WebCrypto and a Map-backed IndexedDB
// that structured-clones what it stores, the way the browser does.
func loadCredentialScript(t *testing.T) js.Value {
	t.Helper()
	src, err := os.ReadFile("../../../web-client/public/wendy-credentials.js")
	if err != nil {
		t.Fatal(err)
	}
	js.Global().Call("eval", `
globalThis.self = globalThis;
globalThis.fakeIDB = new Map();
globalThis.indexedDB = { open() {
  const request = {};
  setTimeout(() => {
    const store = {
      get: (k) => ({ result: structuredClone(fakeIDB.get(k)) }),
      put: (v, k) => { fakeIDB.set(k, structuredClone(v)); return { result: k }; },
      delete: (k) => { fakeIDB.delete(k); return { result: undefined }; },
      getAllKeys: () => ({ result: [...fakeIDB.keys()] }),
    };
    request.result = { transaction() { const tx = { objectStore: () => store }; setTimeout(() => tx.oncomplete()); return tx; } };
    request.onsuccess();
  });
  return request;
} };`)
	js.Global().Call("eval", string(src))
	return js.Global().Get("fakeIDB")
}

func TestCredentialStoreWrapsTheSeed(t *testing.T) {
	idb := loadCredentialScript(t)
	st := browserCredentialStore{}
	seed := bytes.Repeat([]byte{0x5a}, 32)
	const aad = "operator-key:tenant:operator"
	if err := st.SaveWrapped([]byte(`{"version":2}`), seed, aad); err != nil {
		t.Fatal(err)
	}
	record := idb.Call("get", "tenant:operator")
	key := record.Get("wrappingKey")
	if record.Get("session").String() != `{"version":2}` || key.Get("extractable").Bool() || key.Get("algorithm").Get("name").String() != "AES-GCM" || record.Get("iv").Length() != 12 {
		t.Fatal("record is not a session plus a non-extractable AES-GCM wrapped seed")
	}
	wrapped := make([]byte, record.Get("wrappedSeed").Get("byteLength").Int())
	js.CopyBytesToGo(wrapped, js.Global().Get("Uint8Array").New(record.Get("wrappedSeed")))
	if bytes.Contains(wrapped, seed[:16]) {
		t.Fatal("seed stored in plaintext")
	}
	if got, err := st.LoadKey(aad); err != nil || !bytes.Equal(got, seed) {
		t.Fatalf("unwrap: %x, %v", got, err)
	}
	if _, err := st.LoadKey("operator-key:tenant:another"); err == nil {
		t.Fatal("seed unwrapped for another operator")
	}
	if raw, err := st.Load(); err != nil || string(raw) != `{"version":2}` {
		t.Fatalf("load: %q, %v", raw, err)
	}
	if err := st.Save([]byte(`{"privateKey":"x"}`)); err == nil {
		t.Fatal("saved a session that carries its key")
	}
	if err := st.Clear(); err != nil || idb.Call("has", "tenant:operator").Bool() {
		t.Fatal("sign-out kept the record")
	}
}

func TestCredentialStoreReplacesAPlaintextRecord(t *testing.T) {
	idb := loadCredentialScript(t)
	st := browserCredentialStore{}
	legacy := `{"version":1,"privateKey":"-----BEGIN PRIVATE KEY-----\ntest-only\n-----END PRIVATE KEY-----\n","profile":{"tenant":"tenant","subject":"operator"}}`
	idb.Call("set", "session", legacy)
	if raw, err := st.Load(); err != nil || string(raw) != legacy {
		t.Fatalf("legacy record not readable for migration: %q, %v", raw, err)
	}
	if _, err := st.LoadKey("operator-key:tenant:operator"); err == nil {
		t.Fatal("a plaintext record has no wrapped key")
	}
	if err := st.SaveWrapped([]byte(`{"version":2}`), bytes.Repeat([]byte{1}, 32), "operator-key:tenant:operator"); err != nil {
		t.Fatal(err)
	}
	if record := idb.Call("get", "tenant:operator"); record.Type() == js.TypeString || strings.Contains(record.Get("session").String(), "PRIVATE KEY") {
		t.Fatal("plaintext record survived the rewrap")
	}
	if idb.Call("has", "session").Bool() {
		t.Fatal("the single-slot record was not moved to its organization")
	}
}

// This browser's session keys (registry and approval) survive sign-out and a
// later sign-in of the same account (WDY-4375, "Also ruled"), and are kept
// per auth issuer, tenant and subject: no other account gets them.
func TestSessionKeysSurviveSignOutOfTheSameAccount(t *testing.T) {
	idb := loadCredentialScript(t)
	st := browserCredentialStore{}
	const aad = "operator-key:tenant:operator"
	profile := browserauth.Profile{Issuer: "https://auth.test", Tenant: "tenant", Subject: "operator"}
	signIn := func() {
		t.Helper()
		if err := st.SaveWrapped([]byte(`{"version":2}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
			t.Fatal(err)
		}
	}
	signIn()
	if _, err := browserRegistryKey(profile, false, false); err == nil {
		t.Fatal("unwrap found a registry key before one was made")
	}
	registry, err := browserRegistryKey(profile, true, false)
	if err != nil {
		t.Fatal(err)
	}
	approval, err := browserApprovalKey(profile, true, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := registry.Bytes()
	entry := idb.Call("get", "keys:session-key\nhttps://auth.test\ntenant\noperator")
	for _, kind := range []string{"registry", "approval"} {
		e := entry.Get(kind)
		if e.Type() != js.TypeObject || e.Get("wrappingKey").Get("extractable").Bool() || e.Get("wrappingKey").Get("algorithm").Get("name").String() != "AES-GCM" {
			t.Fatalf("%s key is not wrapped under a non-extractable AES-GCM key", kind)
		}
		if bytes.Contains(goBytes(js.Global().Get("Uint8Array").New(e.Get("wrapped"))), raw[:16]) {
			t.Fatalf("%s key stored in plaintext", kind)
		}
	}
	if record := idb.Call("get", "tenant:operator"); !record.Get("wrappedRegistryKey").IsUndefined() || !record.Get("approvalWrappingKey").IsUndefined() {
		t.Fatal("a session key is kept in the sign-in record")
	}

	// Sign out of every organization: tokens and the session go, keys stay.
	if _, err := storageCall("forget", ""); err != nil {
		t.Fatal(err)
	}
	if idb.Call("has", "tenant:operator").Bool() || idb.Call("has", "current").Bool() {
		t.Fatal("sign-out kept the sign-in")
	}
	signIn()
	again, err := browserRegistryKey(profile, false, false)
	if err != nil || !bytes.Equal(again.PublicKey().Bytes(), registry.PublicKey().Bytes()) {
		t.Fatalf("same-account sign-in lost the registry key: %v", err)
	}
	if a, err := browserApprovalKey(profile, false, false); err != nil || !bytes.Equal(a.PublicKey().Bytes(), approval.PublicKey().Bytes()) {
		t.Fatalf("same-account sign-in lost the approval key: %v", err)
	}

	// Another subject, tenant or environment gets nothing, and makes its own.
	for _, other := range []browserauth.Profile{
		{Issuer: "https://auth.test", Tenant: "tenant", Subject: "another"},
		{Issuer: "https://auth.test", Tenant: "other-tenant", Subject: "operator"},
		{Issuer: "https://auth.other", Tenant: "tenant", Subject: "operator"},
	} {
		if _, err := browserRegistryKey(other, false, false); err == nil {
			t.Fatalf("%+v got this account's registry key", other)
		}
		if _, err := browserApprovalKey(other, false, false); err == nil {
			t.Fatalf("%+v got this account's approval key", other)
		}
		made, err := browserRegistryKey(other, true, false)
		if err != nil || bytes.Equal(made.PublicKey().Bytes(), registry.PublicKey().Bytes()) {
			t.Fatalf("%+v: %v", other, err)
		}
	}
	// An entry copied under another account's label does not open.
	idb.Call("set", "keys:session-key\nhttps://auth.test\ntenant\nthief", entry)
	if _, err := browserRegistryKey(browserauth.Profile{Issuer: "https://auth.test", Tenant: "tenant", Subject: "thief"}, false, false); err == nil {
		t.Fatal("a copied key entry opened for another account")
	}
	// No identity, no key.
	if _, err := browserRegistryKey(browserauth.Profile{Tenant: "tenant", Subject: "operator"}, true, false); err == nil {
		t.Fatal("key made for a profile without an issuer")
	}
	// Rotate replaces the key for this account.
	rotated, err := browserRegistryKey(profile, true, true)
	if err != nil || bytes.Equal(rotated.PublicKey().Bytes(), registry.PublicKey().Bytes()) {
		t.Fatalf("rotate kept the key: %v", err)
	}
}

// A registry key saved in the sign-in record by an earlier worker moves to
// the account's key store on first use.
func TestRegistryKeyMovesOutOfTheSignInRecord(t *testing.T) {
	idb := loadCredentialScript(t)
	st := browserCredentialStore{}
	const aad = "operator-key:tenant:operator"
	if err := st.SaveWrapped([]byte(`{"version":2}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
		t.Fatal(err)
	}
	legacy, _ := registrycrypto.KEM.GenerateKey()
	raw, _ := legacy.Bytes()
	buf := js.Global().Get("Uint8Array").New(len(raw))
	js.CopyBytesToJS(buf, raw)
	// The earlier worker's saveRegistryKey, inlined.
	js.Global().Call("eval", `globalThis.legacySave = async (aad, key) => {
  const registryWrappingKey = await crypto.subtle.generateKey({ name: "AES-GCM", length: 256 }, false, ["encrypt", "decrypt"]);
  const registryIV = crypto.getRandomValues(new Uint8Array(12));
  const wrappedRegistryKey = await crypto.subtle.encrypt({ name: "AES-GCM", iv: registryIV, additionalData: new TextEncoder().encode("registry-" + aad) }, registryWrappingKey, key);
  fakeIDB.set("tenant:operator", { ...fakeIDB.get("tenant:operator"), registryWrappingKey, registryIV, wrappedRegistryKey });
};`)
	done := make(chan struct{})
	js.Global().Call("legacySave", aad, buf).Call("then", js.FuncOf(func(js.Value, []js.Value) any { close(done); return nil }))
	<-done
	profile := browserauth.Profile{Issuer: "https://auth.test", Tenant: "tenant", Subject: "operator"}
	got, err := browserRegistryKey(profile, false, false)
	if err != nil || !bytes.Equal(got.PublicKey().Bytes(), legacy.PublicKey().Bytes()) {
		t.Fatalf("legacy key not found: %v", err)
	}
	if err := st.Clear(); err != nil || idb.Call("has", "tenant:operator").Bool() {
		t.Fatal("sign-out kept the record")
	}
	if got, err := browserRegistryKey(profile, false, false); err != nil || !bytes.Equal(got.PublicKey().Bytes(), legacy.PublicKey().Bytes()) {
		t.Fatalf("moved key lost at sign-out: %v", err)
	}
}

// The LTE report state survives a token refresh and goes with sign-out.
func TestLTEKeptLivesWithTheSignIn(t *testing.T) {
	loadCredentialScript(t)
	st := browserCredentialStore{}
	const aad = "operator-key:tenant:operator"
	if err := st.SaveWrapped([]byte(`{"version":2}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
		t.Fatal(err)
	}
	if _, err := storageCall("saveLteKept", aad, "dev", `{"i":{"sequence":"3"}}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWrapped([]byte(`{"version":2,"refreshed":true}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
		t.Fatal(err)
	}
	if v, err := storageCall("loadLteKept", aad, "dev"); err != nil || v.String() != `{"i":{"sequence":"3"}}` {
		t.Fatalf("kept lost by a session save: %v", err)
	}
	if v, _ := storageCall("loadLteKept", "operator-key:tenant:another", "dev"); v.String() != "" {
		t.Fatal("kept served to another operator")
	}
	if err := st.Clear(); err != nil {
		t.Fatal(err)
	}
	if v, _ := storageCall("loadLteKept", aad, "dev"); v.String() != "" {
		t.Fatal("kept survived sign-out")
	}
}

func goBytes(v js.Value) []byte {
	b := make([]byte, v.Length())
	js.CopyBytesToGo(b, v)
	return b
}
