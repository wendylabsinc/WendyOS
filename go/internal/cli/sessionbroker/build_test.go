//go:build !windows

package sessionbroker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"google.golang.org/grpc/metadata"
)

func TestBrokerBuildTracksBundledHelperReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wendy")
	old := HelperExecutable
	HelperExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { HelperExecutable = old })
	write := func(contents string) {
		t.Helper()
		next := path + ".next"
		if err := os.WriteFile(next, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, path); err != nil {
			t.Fatal(err)
		}
	}
	write("first build")
	id, err := expectedBuildID()
	if err != nil {
		t.Fatal(err)
	}
	state := stateFile{BuildID: id, Executable: path}
	write("first build")
	if err := state.checkBuild(); err != nil {
		t.Fatalf("identical build was not reused: %v", err)
	}
	write("other build")
	if err := state.checkBuild(); err == nil {
		t.Fatal("reused the old build after an atomic update")
	}
	if err := (stateFile{BuildID: id}).checkBuild(); err == nil {
		t.Fatal("reused an old build that did not record its executable")
	}
	if err := state.checkResponse(metadata.Pairs(brokerBuildHeader, "another owner")); err == nil {
		t.Fatal("accepted a live handshake from a different broker than the publication")
	}
}

// The desktop app's bundled CLI and a standalone CLI share one settings
// directory. Neither may replace the other's compatible broker.
func TestBrokerBuildKeepsAnotherInstallationsBroker(t *testing.T) {
	dir := t.TempDir()
	old := HelperExecutable
	t.Cleanup(func() { HelperExecutable = old })
	builds := map[string]string{}
	for _, name := range []string{"app-bundled", "standalone"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name+" build"), 0700); err != nil {
			t.Fatal(err)
		}
		id, err := executableBuildID(path)
		if err != nil {
			t.Fatal(err)
		}
		builds[path] = id
	}
	app, standalone := filepath.Join(dir, "app-bundled"), filepath.Join(dir, "standalone")
	HelperExecutable = func() (string, error) { return standalone, nil }
	if err := (stateFile{BuildID: builds[app], Executable: app}).checkBuild(); err != nil {
		t.Fatalf("standalone CLI replaced the app's broker: %v", err)
	}
	HelperExecutable = func() (string, error) { return app, nil }
	if err := (stateFile{BuildID: builds[standalone], Executable: standalone}).checkBuild(); err != nil {
		t.Fatalf("app replaced the standalone CLI's broker: %v", err)
	}
}

func TestInvalidationCancelsQueuedDirectBrokerUpgrade(t *testing.T) {
	root := shortTempDir(t)
	old := configDir
	configDir = func() (string, error) { return root, nil }
	t.Cleanup(func() { configDir = old })
	dir, err := brokerDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Key: "test", Host: "device", Addr: "device:50052", CertFingerprint: "cert", Expected: certs.WendyIdentity{OrgID: 1, EntityType: "asset", EntityID: "1"}, ReplacementID: uuid.New()}
	socket, state := spec.paths(dir)
	lock, held, err := acquireIdentityLock(socket)
	if err != nil || !held {
		t.Fatalf("acquire old owner: %v", err)
	}
	defer lock.Close()
	if err := os.WriteFile(replacementPath(state, spec.ReplacementID), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { done <- Run(ctx, base64.RawURLEncoding.EncodeToString(data), time.Minute, nil) }()
	if err := InvalidateAll(); err != nil {
		t.Fatal(err)
	}
	releaseLock(lock)
	if err := <-done; !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked upgrade should stop at its missing ticket: %v", err)
	}
	if _, err := os.Stat(state); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("revoked upgrade published a session: %v", err)
	}
}
