package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/assets"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

func TestEmbeddedSharesCatalogAndRefusesDeniedRealm(t *testing.T) {
	useConfigDir(t)
	t.Setenv("WENDY_SECRET_STORE", "file")
	h := Services{Resources: assets.FS}
	ctx := t.Context()
	embedded, closeServer, err := h.Embedded(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeServer)
	cli, err := h.Server(&config.Config{}, []string{"all"})
	if err != nil {
		t.Fatal(err)
	}
	protocol, err := cli.newProtocolServer()
	if err != nil {
		t.Fatal(err)
	}

	var want, got []string
	for _, tool := range protocolTools(t, protocol) {
		want = append(want, tool.Name)
	}
	for _, tool := range protocolTools(t, embedded) {
		got = append(got, tool.Name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) || !slices.Contains(got, "ros2_lidar_summary") {
		t.Fatalf("embedded tools %v, want %v", got, want)
	}
	closeServer()

	token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"allow_mcp":false}`)) + ".sig"
	cfg := &config.Config{Auth: []config.AuthConfig{{CloudGRPC: "cloud.invalid:443", APIKey: token}}}
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if _, stop, err := h.Embedded(ctx); err == nil || !strings.Contains(err.Error(), "Allow MCP") {
		if stop != nil {
			stop()
		}
		t.Fatalf("started despite realm denial: %v", err)
	}
}

func TestEmbeddedProfileFailureDoesNotUseStaleCredentials(t *testing.T) {
	useConfigDir(t)
	h := Services{}
	s, err := h.Server(nil, []string{"all"})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{laterLogin}}); err != nil {
		t.Fatal(err)
	}
	auth, err := s.cloudAuthEntry("")
	if err != nil || auth.CloudGRPC != laterLogin.CloudGRPC {
		t.Fatalf("initial credentials: %v", err)
	}
	starter := &fakeStarter{}
	s.SetLoginStarter(starter.start)
	stubLoginBrowser(t, false)
	unavailable := errors.New("storage failure with private details")
	s.profile.load = func() (*config.Config, error) { return nil, unavailable }
	if got, err := s.cloudAuthEntry(""); got != nil || !errors.Is(err, errProfileUnavailable) {
		t.Fatalf("unavailable profile still yielded credentials or exposed storage error: %v", err)
	}
	if state, err := s.authState(time.Now()); state != "unavailable" || !errors.Is(err, errProfileUnavailable) {
		t.Fatalf("auth state = %q %v", state, err)
	}
	if devices, err := s.listCloudDevices(context.Background(), ""); devices != nil || !errors.Is(err, errProfileUnavailable) {
		t.Fatalf("unavailable inventory: %v", err)
	}
	if got, err := s.profile.currentAuth(auth); got != nil || !errors.Is(err, errProfileUnavailable) {
		t.Fatalf("held connection reused an unavailable login: %v", err)
	}
	login, err := s.handleAuthLogin(t.Context(), callToolReq("auth_login", nil))
	if err != nil || !login.IsError || starter.callCount() != 0 {
		t.Fatalf("unavailable profile started replacement login: %v", err)
	}
	s.profile.load = config.Load
	if _, err := s.cloudAuthEntry(""); err != nil {
		t.Fatalf("profile did not recover: %v", err)
	}
}

func TestConcurrentHostCreationLeavesOtherProfilesAlone(t *testing.T) {
	useConfigDir(t)
	if err := config.Save(&config.Config{Auth: []config.AuthConfig{laterLogin}}); err != nil {
		t.Fatal(err)
	}
	other := New(&config.Config{}, nil)
	// Embedded servers may be started from several independent chat sessions.
	// Constructing any of them used to change the next read on every server.
	for i := 0; i < 4; i++ {
		t.Run("session", func(t *testing.T) {
			t.Parallel()
			s, err := (Services{}).Server(nil, []string{"all"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.cloudAuthEntry(""); err != nil {
				t.Fatal(err)
			}
			if auth, err := other.cloudAuthEntry(""); auth != nil || err == nil {
				t.Fatal("in-memory server adopted credentials from a different host")
			}
		})
	}
}
