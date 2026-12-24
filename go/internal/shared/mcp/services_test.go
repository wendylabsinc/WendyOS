package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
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
	cli.SetCommandLauncher(func(context.Context, []string, []string, io.Writer, io.Writer) error {
		t.Fatal("listing tools launched a worker")
		return nil
	})
	protocol, err := cli.newProtocolServer()
	if err != nil {
		t.Fatal(err)
	}

	var want, got []string
	for _, tool := range protocolTools(t, protocol) {
		if tool.Name != "device_update_agent" {
			want = append(want, tool.Name)
		}
	}
	for _, tool := range protocolTools(t, embedded) {
		got = append(got, tool.Name)
	}
	if protocol.GetTool("device_update_agent") == nil || embedded.GetTool("device_update_agent") != nil {
		t.Fatal("the updater must be confined to the CLI host")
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

func TestEmbeddedAgentUpdateCannotBeReenabled(t *testing.T) {
	s := New(&config.Config{}, nil)
	s.SetCommandLauncher(func(context.Context, []string, []string, io.Writer, io.Writer) error {
		t.Fatal("embedded host launched a CLI worker")
		return nil
	})
	srv, closeServer, err := s.Embedded(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeServer)
	for _, group := range []string{"setup", "all"} {
		result := callProtocolTool(t, srv, "wendy_tools", map[string]any{"groups": []string{group}})
		list := toolResultText(t, &result)
		if result.IsError || !strings.Contains(list, "os_update_status") || strings.Contains(list, "device_update_agent") {
			t.Fatalf("group %s: %s", group, list)
		}
	}
	// Simulate a client with a cached CLI catalog sending a direct request.
	raw := srv.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"device_update_agent","arguments":{}}}`))
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var response struct{ Error struct{ Code int } }
	if json.Unmarshal(data, &response) != nil || response.Error.Code != mcpgo.INVALID_PARAMS {
		t.Fatalf("expected unknown tool, got %s", data)
	}
}

func TestAgentUpdateRequiresHostWorker(t *testing.T) {
	t.Setenv("WENDY_AGENT_SOCKET", "")
	for _, host := range []string{"standalone", "cli", "relay"} {
		t.Run(host, func(t *testing.T) {
			s := New(&config.Config{}, nil)
			if err := s.SetToolGroups([]string{"all"}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			if host != "standalone" {
				s.SetCommandLauncher(func(_ context.Context, args, env []string, stdout, stderr io.Writer) error {
					calls++
					if !slices.Equal(args, []string{"--json", "--device", "fixture:50051", "device", "update"}) {
						t.Fatalf("worker args %v", args)
					}
					_, err := io.WriteString(stdout, `{"status":"up-to-date","version":"2"}`)
					return err
				})
			}
			if host == "relay" {
				s.relay = true
				s.setBindingPolicy(&BindingPolicy{Tools: []string{"device_update_agent"}, Confirm: func(context.Context, string, map[string]any) bool { return false }})
			}
			err := s.run(t.Context(), func(srv *server.MCPServer) error {
				if host == "standalone" {
					if srv.GetTool("device_update_agent") != nil {
						t.Fatal("standalone host offered a CLI-only update")
					}
					return nil
				}
				if srv.GetTool("device_update_agent") == nil {
					t.Fatal("missing update tool")
				}
				if host == "relay" {
					if !deniedByBinding(callProtocolTool(t, srv, "device_update_agent")) || calls != 0 {
						t.Fatal("denied update bypassed confirmation")
					}
					return nil
				}
				conn := startFakeContainerServer(t, &fakeContainerServer{})
				conn.Host, conn.Addr = "fixture", "fixture:50051"
				s.SetConn(conn)
				result := callProtocolTool(t, srv, "device_update_agent")
				if result.IsError || calls != 1 || !strings.Contains(toolResultText(t, &result), "up-to-date") {
					t.Fatalf("CLI update: %v", result)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
