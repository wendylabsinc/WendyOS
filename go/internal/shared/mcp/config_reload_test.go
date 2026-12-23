package mcp

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func useConfigDir(t *testing.T) {
	t.Helper()
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
}

var laterLogin = config.AuthConfig{CloudGRPC: "grpc.a.sh:443", Certificates: []config.CertificateInfo{{OrganizationID: 7}}}

// device_set_default stays registered so published relay catalogs that list it
// still pair, but Wendy no longer saves a default device: the call fails and
// leaves the config alone.
func TestDeviceSetDefaultIsUnsupported(t *testing.T) {
	useConfigDir(t)
	srv := New(&config.Config{}, nil)
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{laterLogin}}); err != nil {
		t.Fatal(err)
	}
	result, err := srv.callTool(context.Background(), "device_set_default", map[string]any{"address": "thor.local:50051"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || structuredMap(t, result)["error_code"] != string(errCodeUnsupported) {
		t.Fatalf("device_set_default = %+v, want an UNSUPPORTED error", result)
	}
	onDisk, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(onDisk.Auth) != 1 || onDisk.Auth[0].CloudGRPC != "grpc.a.sh:443" {
		t.Fatalf("device_set_default changed the config: %+v", onDisk.Auth)
	}
}

func TestCloudAuthEntryReadsALoginWrittenAfterStartup(t *testing.T) {
	useConfigDir(t)
	srv := New(&config.Config{}, nil)
	srv.profile.load = config.Load
	if _, err := srv.cloudAuthEntry(""); err == nil {
		t.Fatal("not logged in yet: want an error")
	}
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{laterLogin}}); err != nil {
		t.Fatal(err)
	}
	auth, err := srv.cloudAuthEntry("")
	if err != nil {
		t.Fatalf("cloudAuthEntry after a login in another process: %v", err)
	}
	if auth.CloudGRPC != "grpc.a.sh:443" {
		t.Fatalf("auth = %+v, want the new login", auth)
	}
}

func TestCurrentConfigFallsBackToTheStartupSnapshot(t *testing.T) {
	startup := &config.Config{DefaultBuildHost: "startup.local"}
	srv := New(startup, nil)

	if got, err := srv.currentConfig(); err != nil || got != startup {
		t.Fatal("with reloading off (tests, in-memory servers) currentConfig must be the startup snapshot")
	}
	srv.profile.load = func() (*config.Config, error) { return nil, errors.New("config.json unreadable") }
	if got, err := srv.currentConfig(); err != nil || got != startup {
		t.Fatal("an unreadable config.json must fall back to the startup snapshot, not nil")
	}
}

func TestEmbeddedProfilesFollowOnlySelectedIdentity(t *testing.T) {
	account := func(name string) config.AuthConfig {
		return config.AuthConfig{Name: name, CloudGRPC: "cloud.invalid:443", Certificates: []config.CertificateInfo{{OrganizationID: 7, UserID: name}}}
	}
	a, b := account("alpha"), account("beta")
	disk := &config.Config{CurrentContext: b.Name, Auth: []config.AuthConfig{a, b}}
	load := func() (*config.Config, error) { return disk, nil }
	var wg sync.WaitGroup
	var servers [2]*mcpServer
	for i, selected := range []config.AuthConfig{a, b} {
		wg.Go(func() {
			s := New(&config.Config{CurrentContext: selected.Name, Auth: []config.AuthConfig{a, b}}, nil)
			servers[i] = s
			marker := errors.New(selected.Name)
			s.SetCloudProfile(load, func(_ context.Context, current *config.AuthConfig) error { return marker })
			_, stop, err := s.Embedded(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(stop)
			for _, endpoint := range []string{"", selected.CloudGRPC} {
				got, err := s.cloudAuthEntry(endpoint)
				if err != nil || got.Name != selected.Name {
					t.Errorf("wrong account for %s: %v", selected.Name, err)
					return
				}
				if _, _, err := s.profile.token(got)(t.Context()); !errors.Is(err, marker) {
					t.Errorf("wrong provider for %s", selected.Name)
				}
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	disk.CurrentContext = a.Name
	a.APIKey = "rotated"
	disk.Auth[0] = a
	if auth, err := servers[0].cloudAuthEntry(""); err != nil || auth.APIKey != "rotated" {
		t.Fatalf("rotation: %v", err)
	}
	if auth, err := servers[1].cloudAuthEntry(""); err != nil || auth.Name != b.Name {
		t.Fatalf("changed default: %v", err)
	}
	replacement := b
	replacement.Name = a.Name
	for _, entries := range [][]config.AuthConfig{{b}, {replacement, b}} {
		disk.Auth = entries
		if auth, err := servers[0].cloudAuthEntry(""); auth != nil || !errors.Is(err, errProfileUnavailable) {
			t.Fatalf("removed login resolved: %v", err)
		}
		if auth, err := servers[0].profile.currentAuth(&a); auth != nil || !errors.Is(err, errProfileUnavailable) {
			t.Fatalf("reconnect used a replacement: %v", err)
		}
	}
}

func TestEmbeddedProfileRejectsLateSelectionAndRefreshReplacement(t *testing.T) {
	cfg := &config.Config{CurrentContext: "current", Auth: []config.AuthConfig{{Name: "current", CloudGRPC: "cloud.invalid:443", APIKey: "original"}}}
	for _, startup := range []*config.Config{{}, cfg} {
		s := New(startup, nil)
		s.SetCloudProfile(func() (*config.Config, error) { return cfg, nil }, func(_ context.Context, a *config.AuthConfig) error {
			a.APIKey = "replacement"
			return nil
		})
		s.pinEmbeddedProfile()
		auth, err := s.cloudAuthEntry("")
		if len(startup.Auth) == 0 {
			if auth != nil || err == nil {
				t.Fatal("signed-out chat adopted a later account")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.profile.token(auth)(t.Context()); !errors.Is(err, errProfileUnavailable) {
			t.Fatalf("replacement at refresh: %v", err)
		}
	}
}
