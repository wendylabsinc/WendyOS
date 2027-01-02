//go:build js && wasm

package main

import (
	"bytes"
	"crypto/hpke"
	"os"
	"strings"
	"syscall/js"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/browserauth"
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

func TestBrowserRegistrationRequiresExplicitApprovalPreparation(t *testing.T) {
	loadCredentialScript(t)
	profile := browserauth.Profile{Issuer: "https://issuer.example", Tenant: "tenant", Subject: "operator"}
	key, err := browserRegistryKey(profile, true, false)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := browserRegistryRegistration(profile, key, false, false, "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.GetApprovalPublicKey()) != 0 || plain.GetMachineName() != "" {
		t.Fatal("plain registration contains approval fields")
	}
	prepared, err := browserRegistryRegistration(profile, key, true, false, "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	if len(prepared.GetApprovalPublicKey()) == 0 || prepared.GetMachineName() != "Laptop" ||
		!bytes.Equal(plain.GetPublicKey(), prepared.GetPublicKey()) {
		t.Fatal("preparation must add approval fields to the same registry key")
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
// signInAs saves a sign-in record for tenant:operator made with issuer.
func signInAs(t *testing.T, issuer string) {
	t.Helper()
	session := `{"version":2,"profile":{"issuer":"` + issuer + `","tenant":"tenant","subject":"operator"}}`
	if err := (browserCredentialStore{}).SaveWrapped([]byte(session), bytes.Repeat([]byte{0x5a}, 32), "operator-key:tenant:operator"); err != nil {
		t.Fatal(err)
	}
}

// legacySeed stores key in the sign-in record the way an earlier worker did.
func legacySeed(t *testing.T, kind string, key []byte) {
	t.Helper()
	js.Global().Call("eval", `globalThis.legacySave = async (aad, key, kind) => {
  const Kind = kind[0].toUpperCase() + kind.slice(1);
  const wrappingKey = await crypto.subtle.generateKey({ name: "AES-GCM", length: 256 }, false, ["encrypt", "decrypt"]);
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const wrapped = await crypto.subtle.encrypt({ name: "AES-GCM", iv, additionalData: new TextEncoder().encode(kind + "-" + aad) }, wrappingKey, key);
  fakeIDB.set("tenant:operator", { ...fakeIDB.get("tenant:operator"), [kind + "WrappingKey"]: wrappingKey, [kind + "IV"]: iv, ["wrapped" + Kind + "Key"]: wrapped });
};`)
	buf := js.Global().Get("Uint8Array").New(len(key))
	js.CopyBytesToJS(buf, key)
	done := make(chan struct{})
	js.Global().Call("legacySave", "operator-key:tenant:operator", buf, kind).Call("then", js.FuncOf(func(js.Value, []js.Value) any { close(done); return nil }))
	<-done
}

func legacyFields(idb js.Value) bool {
	record := idb.Call("get", "tenant:operator")
	for _, f := range []string{"registryWrappingKey", "registryIV", "wrappedRegistryKey", "approvalWrappingKey", "approvalIV", "wrappedApprovalKey"} {
		if record.Type() == js.TypeObject && !record.Get(f).IsUndefined() {
			return true
		}
	}
	return false
}

// Keys an earlier worker saved in the sign-in record move to the account's
// key store on first use by the same account (issuer included) and leave the
// record. A sign-in to the same slot by another issuer, without sign-out in
// between, gets neither those keys nor the LTE report state.
func TestLegacyKeysMoveOnlyForTheSameAccount(t *testing.T) {
	const first, second = "https://auth.test/realms/first", "https://auth.test/realms/second"
	const aad = "operator-key:tenant:operator"
	profile := func(issuer string) browserauth.Profile {
		return browserauth.Profile{Issuer: issuer, Tenant: "tenant", Subject: "operator"}
	}
	seed := func(t *testing.T, idb js.Value) (registry, approval []byte) {
		legacy, _ := registrycrypto.KEM.GenerateKey()
		registry, _ = legacy.Bytes()
		approval = bytes.Repeat([]byte{9}, 32)
		legacySeed(t, "registry", registry)
		legacySeed(t, "approval", approval)
		if _, err := storageCall("saveLteKept", aad, "dev", "first-state"); err != nil {
			t.Fatal(err)
		}
		return registry, approval
	}
	samePublic := func(t *testing.T, p browserauth.Profile, raw []byte) bool {
		got, err := browserRegistryKey(p, false, false)
		if err != nil {
			return false
		}
		want, _ := registrycrypto.KEM.NewPrivateKey(raw)
		return bytes.Equal(got.PublicKey().Bytes(), want.PublicKey().Bytes())
	}
	otherIssuerGetsNothing := func(t *testing.T, idb js.Value) {
		t.Helper()
		signInAs(t, second)
		if legacyFields(idb) {
			t.Error("legacy key fields carried to another issuer")
		}
		if v, _ := storageCall("loadLteKept", aad, "dev"); v.String() != "" {
			t.Error("LTE report state carried to another issuer")
		}
		if _, err := browserRegistryKey(profile(second), false, false); err == nil {
			t.Error("another issuer got a registry key")
		}
		if _, err := browserApprovalKey(profile(second), false, false); err == nil {
			t.Error("another issuer got an approval key")
		}
	}

	t.Run("same account", func(t *testing.T) {
		idb := loadCredentialScript(t)
		signInAs(t, first)
		registry, _ := seed(t, idb)
		signInAs(t, first) // token refresh
		if !legacyFields(idb) {
			t.Fatal("refresh of the same account dropped unmoved keys")
		}
		if v, _ := storageCall("loadLteKept", aad, "dev"); v.String() != "first-state" {
			t.Fatal("refresh of the same account dropped LTE report state")
		}
		if !samePublic(t, profile(first), registry) {
			t.Fatal("legacy registry key not moved")
		}
		if _, err := browserApprovalKey(profile(first), false, false); err != nil {
			t.Fatal(err)
		}
		if legacyFields(idb) {
			t.Fatal("moved keys left in the sign-in record")
		}
		if _, err := storageCall("forget", ""); err != nil {
			t.Fatal(err)
		}
		signInAs(t, first)
		if !samePublic(t, profile(first), registry) {
			t.Fatal("moved key lost at sign-out")
		}
	})
	t.Run("issuer switch before migration", func(t *testing.T) {
		idb := loadCredentialScript(t)
		signInAs(t, first)
		seed(t, idb)
		otherIssuerGetsNothing(t, idb)
	})
	t.Run("issuer switch after migration", func(t *testing.T) {
		idb := loadCredentialScript(t)
		signInAs(t, first)
		registry, _ := seed(t, idb)
		if !samePublic(t, profile(first), registry) {
			t.Fatal("legacy key not moved")
		}
		if _, err := browserApprovalKey(profile(first), false, false); err != nil {
			t.Fatal(err)
		}
		otherIssuerGetsNothing(t, idb)
		signInAs(t, first)
		if !samePublic(t, profile(first), registry) {
			t.Fatal("first account lost its moved key")
		}
	})
	t.Run("issuer switch, fresh state", func(t *testing.T) {
		idb := loadCredentialScript(t)
		signInAs(t, first)
		made, err := browserRegistryKey(profile(first), true, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := storageCall("saveLteKept", aad, "dev", "first-state"); err != nil {
			t.Fatal(err)
		}
		otherIssuerGetsNothing(t, idb)
		signInAs(t, first)
		if again, err := browserRegistryKey(profile(first), false, false); err != nil || !bytes.Equal(again.PublicKey().Bytes(), made.PublicKey().Bytes()) {
			t.Fatalf("first account lost its key: %v", err)
		}
	})
	t.Run("record without an issuer", func(t *testing.T) {
		idb := loadCredentialScript(t)
		if err := (browserCredentialStore{}).SaveWrapped([]byte(`{"version":2}`), bytes.Repeat([]byte{1}, 32), aad); err != nil {
			t.Fatal(err)
		}
		seed(t, idb)
		if _, err := browserRegistryKey(profile(first), false, false); err == nil {
			t.Fatal("legacy key moved from a record that names no issuer")
		}
	})
}

func TestLTEKeptLivesWithTheSignIn(t *testing.T) {
	loadCredentialScript(t)
	st := browserCredentialStore{}
	const aad = "operator-key:tenant:operator"
	if err := st.SaveWrapped([]byte(`{"version":2,"profile":{"issuer":"https://auth.test"}}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
		t.Fatal(err)
	}
	if _, err := storageCall("saveLteKept", aad, "dev", `{"i":{"sequence":"3"}}`); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWrapped([]byte(`{"version":2,"refreshed":true,"profile":{"issuer":"https://auth.test"}}`), bytes.Repeat([]byte{0x5a}, 32), aad); err != nil {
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

// A key an earlier worker kept in a sign-in record survives that record's
// removal by sign-out, or its replacement by another issuer's sign-in, when
// the record names a complete identity; only that identity gets it back.
func TestLegacyKeysSurviveRecordRemoval(t *testing.T) {
	const first, second = "https://auth.test/realms/first", "https://auth.test/realms/second"
	profile := func(issuer string) browserauth.Profile {
		return browserauth.Profile{Issuer: issuer, Tenant: "tenant", Subject: "operator"}
	}
	setup := func(t *testing.T) (js.Value, hpke.PrivateKey) {
		idb := loadCredentialScript(t)
		signInAs(t, first)
		legacy, _ := registrycrypto.KEM.GenerateKey()
		raw, _ := legacy.Bytes()
		legacySeed(t, "registry", raw)
		legacySeed(t, "approval", bytes.Repeat([]byte{9}, 32))
		return idb, legacy
	}
	firstGetsIt := func(t *testing.T, legacy hpke.PrivateKey) {
		t.Helper()
		signInAs(t, first)
		got, err := browserRegistryKey(profile(first), false, false)
		if err != nil || !bytes.Equal(got.PublicKey().Bytes(), legacy.PublicKey().Bytes()) {
			t.Fatalf("original account lost its registry key: %v", err)
		}
		if _, err := browserApprovalKey(profile(first), false, false); err != nil {
			t.Fatalf("original account lost its approval key: %v", err)
		}
	}
	signedOut := func(t *testing.T, idb js.Value) {
		t.Helper()
		if idb.Call("has", "tenant:operator").Bool() {
			t.Fatal("sign-out kept the sign-in record")
		}
	}
	t.Run("sign out of everything", func(t *testing.T) {
		idb, legacy := setup(t)
		if _, err := storageCall("forget", ""); err != nil {
			t.Fatal(err)
		}
		signedOut(t, idb)
		firstGetsIt(t, legacy)
	})
	t.Run("sign out of the tenant", func(t *testing.T) {
		idb, legacy := setup(t)
		if _, err := storageCall("forget", "tenant"); err != nil {
			t.Fatal(err)
		}
		signedOut(t, idb)
		firstGetsIt(t, legacy)
	})
	t.Run("clear", func(t *testing.T) {
		idb, legacy := setup(t)
		if err := (browserCredentialStore{}).Clear(); err != nil {
			t.Fatal(err)
		}
		signedOut(t, idb)
		firstGetsIt(t, legacy)
	})
	t.Run("another issuer signs in", func(t *testing.T) {
		idb, legacy := setup(t)
		signInAs(t, second)
		if legacyFields(idb) {
			t.Fatal("record keys carried to another issuer")
		}
		if _, err := browserRegistryKey(profile(second), false, false); err == nil {
			t.Fatal("another issuer got the registry key")
		}
		if _, err := browserApprovalKey(profile(second), false, false); err == nil {
			t.Fatal("another issuer got the approval key")
		}
		firstGetsIt(t, legacy)
	})
	t.Run("a newer key in the store wins", func(t *testing.T) {
		_, _ = setup(t)
		newer, err := browserRegistryKey(profile(first), true, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := storageCall("forget", ""); err != nil {
			t.Fatal(err)
		}
		signInAs(t, first)
		if got, err := browserRegistryKey(profile(first), false, false); err != nil || !bytes.Equal(got.PublicKey().Bytes(), newer.PublicKey().Bytes()) {
			t.Fatalf("record key replaced the newer one: %v", err)
		}
	})
	for name, session := range map[string]string{
		"no issuer":    `{"version":2,"profile":{"tenant":"tenant","subject":"operator"}}`,
		"no subject":   `{"version":2,"profile":{"issuer":"` + first + `","tenant":"tenant"}}`,
		"another slot": `{"version":2,"profile":{"issuer":"` + first + `","tenant":"tenant","subject":"someone"}}`,
		"not JSON":     `not json`,
	} {
		t.Run("incomplete identity: "+name, func(t *testing.T) {
			idb := loadCredentialScript(t)
			if err := (browserCredentialStore{}).SaveWrapped([]byte(session), bytes.Repeat([]byte{1}, 32), "operator-key:tenant:operator"); err != nil {
				t.Fatal(err)
			}
			legacy, _ := registrycrypto.KEM.GenerateKey()
			raw, _ := legacy.Bytes()
			legacySeed(t, "registry", raw)
			if _, err := storageCall("forget", ""); err != nil {
				t.Fatal(err)
			}
			signedOut(t, idb)
			for _, issuer := range []string{first, second} {
				signInAs(t, issuer)
				if _, err := browserRegistryKey(profile(issuer), false, false); err == nil {
					t.Fatalf("%s got a key from a record with an incomplete identity", issuer)
				}
			}
			keys := 0
			idb.Call("forEach", js.FuncOf(func(_ js.Value, args []js.Value) any {
				if strings.HasPrefix(args[1].String(), "keys:") {
					keys++
				}
				return nil
			}))
			if keys != 0 {
				t.Fatal("key store entry made from an incomplete identity")
			}
		})
	}
}

// A record key that cannot move never blocks sign-out.
func TestBrokenLegacyKeyDoesNotBlockSignOut(t *testing.T) {
	idb := loadCredentialScript(t)
	signInAs(t, "https://auth.test")
	legacySeed(t, "registry", bytes.Repeat([]byte{1}, 32))
	js.Global().Call("eval", `{ const r = fakeIDB.get("tenant:operator"); r.wrappedRegistryKey = new Uint8Array(48).buffer; fakeIDB.set("tenant:operator", r); }`)
	if _, err := storageCall("forget", ""); err != nil {
		t.Fatalf("sign-out failed: %v", err)
	}
	if idb.Call("has", "tenant:operator").Bool() {
		t.Fatal("sign-out kept the record")
	}
}
