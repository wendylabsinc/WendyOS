package profilevault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testProvider(t *testing.T) protector {
	t.Helper()
	key := make([]byte, 32)
	rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	return protector{
		seal: func(p string, b []byte) ([]byte, error) { return a.Seal(nil, nil, b, []byte(p)), nil },
		open: func(p string, b []byte) ([]byte, error) { return a.Open(nil, nil, b, []byte(p)) },
	}
}

func writeFixture(t *testing.T, dir, file string, v []byte) {
	t.Helper()
	path := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, v, 0600); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, dir, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConcurrentMigrationPreservesEverythingAcrossContainerMoves(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		Config:                        `{"unknown":"fixture","auth":[{"refreshToken":"fixture","certificates":[{"privateKey":"fixture"}]}]}`,
		LocalKey:                      "-----BEGIN PRIVATE KEY-----\nZml4dHVyZQ==\n-----END PRIVATE KEY-----\n",
		"tls-sessions/abc.tlssession": "fixture",
		".pem-tmp-123":                "fixture",
		".local-operator-key-123":     "fixture",
		"sessions/.pem-tmp-333":       "fixture",
	}
	for name, body := range files {
		writeFixture(t, dir, name, []byte(body))
	}
	writeFixture(t, dir, "other", []byte("untouched"))
	p := testProvider(t)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := p.prepare(dir); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	copyDir := t.TempDir()
	for name, body := range files {
		data := readFixture(t, dir, name)
		if !bytes.HasPrefix(data, []byte(header)) || bytes.Contains(data, []byte("fixture")) {
			t.Fatalf("unprotected %s", name)
		}
		plain, err := p.reveal(name, data)
		if err != nil || string(plain) != body {
			t.Fatalf("content changed for %s", name)
		}
		if _, err = p.reveal(name+"other", data); !errors.Is(err, ErrUnavailable) {
			t.Fatal("accepted wrong purpose")
		}
		writeFixture(t, copyDir, name, data)
	}
	if string(readFixture(t, dir, "other")) != "untouched" {
		t.Fatal("changed unrelated file")
	}
	writeFixture(t, copyDir, marker, readFixture(t, dir, marker))
	if err := p.prepare(copyDir); err != nil {
		t.Fatal(err)
	}
	if err := testProvider(t).prepare(copyDir); !errors.Is(err, ErrUnavailable) {
		t.Fatal("unrelated app could load profile")
	}
}

func TestFailedVerificationAndInterruptedMigrationAreRetryable(t *testing.T) {
	dir := t.TempDir()
	original := []byte(`{"secret":"fixture"}`)
	writeFixture(t, dir, Config, original)
	before := []byte("-----BEGIN PRIVATE KEY-----\nZml4dHVyZQ==\n-----END PRIVATE KEY-----\n")
	writeFixture(t, dir, LocalKey, before)
	p := testProvider(t)
	broken := p
	broken.open = func(string, []byte) ([]byte, error) { return []byte("wrong"), nil }
	if err := broken.prepare(dir); !errors.Is(err, ErrUnavailable) || !bytes.Equal(original, readFixture(t, dir, Config)) {
		t.Fatal("failed verification replaced original")
	}
	locked := p
	locked.seal = func(name string, b []byte) ([]byte, error) {
		if name == header+LocalKey {
			return nil, errors.New("private fixture text")
		}
		return p.seal(name, b)
	}
	err := locked.prepare(dir)
	if !errors.Is(err, ErrUnavailable) || strings.Contains(err.Error(), "fixture") {
		t.Fatal("unsafe provider error")
	}
	if _, err := os.Stat(filepath.Join(dir, marker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("committed incomplete upgrade")
	}
	partial := readFixture(t, dir, Config)
	if bytes.Equal(partial, original) || !bytes.Equal(before, readFixture(t, dir, LocalKey)) {
		t.Fatal("expected one protected and one pending file")
	}
	if err := p.prepare(dir); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFixture(t, dir, Config), partial) {
		t.Fatal("rewrote a verified sealed record")
	}
}

func TestDamagedOrDowngradedProfileIsNeverOverwritten(t *testing.T) {
	p := testProvider(t)
	dir := t.TempDir()
	if err := p.prepare(dir); err != nil {
		t.Fatal(err)
	}
	secret, err := p.protect(Config, []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	secret[len(secret)-1] ^= 1
	for _, bad := range [][]byte{nil, []byte("{}"), []byte("WENDY-VAULT:2\n"), []byte(header), secret} {
		writeFixture(t, dir, Config, bad)
		if err := p.prepare(dir); !errors.Is(err, ErrUnavailable) {
			t.Errorf("did not reject damaged profile")
		}
		if !bytes.Equal(readFixture(t, dir, Config), bad) {
			t.Fatal("overwrote damaged data")
		}
	}
}

func TestMigrationRejectsSymlinksAndMalformedLegacyFiles(t *testing.T) {
	p := testProvider(t)
	dir := t.TempDir()
	other := t.TempDir()
	writeFixture(t, other, Config, []byte("{}"))
	if err := os.Symlink(filepath.Join(other, Config), filepath.Join(dir, Config)); err != nil {
		t.Skip(err)
	}
	if err := p.prepare(dir); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("symlink accepted: %v", err)
	}
	if string(readFixture(t, other, Config)) != "{}" {
		t.Fatal("modified link target")
	}
	for name, body := range map[string]string{Config: "{malformed", LocalKey: "not a key"} {
		fresh := t.TempDir()
		writeFixture(t, fresh, name, []byte(body))
		if err := p.prepare(fresh); !errors.Is(err, ErrUnavailable) {
			t.Fatal("invalid legacy file accepted")
		}
		if string(readFixture(t, fresh, name)) != body {
			t.Fatal("malformed file overwritten")
		}
	}
}

func TestRestartWithOrphanedMigrationWrites(t *testing.T) {
	p := testProvider(t)
	original := []byte(`{"secret":"saved-login"}`)
	for _, name := range []string{Config, marker} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeFixture(t, dir, Config, original)
			payload := original
			if name == marker {
				payload = []byte(marker)
			}
			blob, err := p.protect(name, payload)
			if err != nil {
				t.Fatal(err)
			}
			for suffix, data := range map[string][]byte{"123": blob, "456": blob[:len(header)+1]} {
				writeFixture(t, dir, stagingPrefix+suffix, data)
				// Older writes shared a namespace with plaintext remnants.
				writeFixture(t, dir, ".pem-tmp-"+suffix, data)
			}
			writeFixture(t, dir, ".pem-tmp-789", original)
			for range 2 {
				if err := p.prepare(dir); err != nil {
					t.Fatal(err)
				}
				for path, want := range map[string][]byte{
					Config: original, marker: []byte(marker), ".pem-tmp-789": original,
					".pem-tmp-123": blob, ".pem-tmp-456": blob[:len(header)+1],
				} {
					got, err := p.reveal(path, readFixture(t, dir, path))
					if err != nil || !bytes.Equal(got, want) {
						t.Fatalf("%s lost or unprotected: %v", path, err)
					}
				}
				if matches, err := filepath.Glob(filepath.Join(dir, stagingPrefix+"*")); err != nil || len(matches) != 0 {
					t.Fatalf("staging files survived: %v, %v", matches, err)
				}
			}
		})
	}
}

func TestObsoleteProfileProtection(t *testing.T) {
	p := testProvider(t)
	dir := t.TempDir()
	stale := []byte(`{"secret":"stale-private-secret"`)
	writeFixture(t, dir, Config, stale)
	writeFixture(t, dir, LocalKey, []byte("bad private key"))
	locked := p
	locked.open = func(string, []byte) ([]byte, error) { return nil, errors.New("locked") }
	if err := locked.migrate(dir, remnant); !errors.Is(err, ErrUnavailable) || !bytes.Equal(readFixture(t, dir, Config), stale) {
		t.Fatal("verification failure did not preserve the original")
	}
	var first []byte
	for range 2 {
		if err := p.migrate(dir, remnant); err != nil {
			t.Fatal(err)
		}
		blob := readFixture(t, dir, Config)
		got, err := p.reveal("obsolete/"+Config, blob)
		if err != nil || !bytes.Equal(got, stale) || bytes.Contains(blob, []byte("stale-private-secret")) {
			t.Fatal("private remnant lost or unprotected")
		}
		if first != nil && !bytes.Equal(first, blob) {
			t.Fatal("rewrote protected remnant")
		}
		first = blob
	}
	if err := p.prepare(dir); !errors.Is(err, ErrUnavailable) {
		t.Fatal("obsolete data accepted as an active profile")
	}
}
