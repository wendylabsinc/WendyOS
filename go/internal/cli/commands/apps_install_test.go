package commands

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/appstore"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

func TestResolveAppStoreAPIBase(t *testing.T) {
	t.Setenv("WENDY_APPSTORE_API", "")
	if got := resolveAppStoreAPIBase("https://example.com/"); got != "https://example.com" {
		t.Errorf("flag precedence: got %q", got)
	}
	t.Setenv("WENDY_APPSTORE_API", "https://env.example.com/")
	if got := resolveAppStoreAPIBase(""); got != "https://env.example.com" {
		t.Errorf("env precedence: got %q", got)
	}
	t.Setenv("WENDY_APPSTORE_API", "")
	if got := resolveAppStoreAPIBase(""); got != defaultAppStoreAPIBase {
		t.Errorf("default: got %q", got)
	}
}

func TestResolveAppImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/apps/jellyfin/image" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"app_id":"jellyfin","source":"dockerhub","repository":"jellyfin/jellyfin","tag":"latest","reference":"docker.io/jellyfin/jellyfin:latest"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ctx := context.Background()

	res, err := appstore.Resolve(ctx, srv.URL, "jellyfin")
	if err != nil {
		t.Fatalf("resolveAppImage: %v", err)
	}
	if res.Reference != "docker.io/jellyfin/jellyfin:latest" {
		t.Errorf("reference = %q", res.Reference)
	}
	if res.Source != "dockerhub" {
		t.Errorf("source = %q", res.Source)
	}

	if _, err := appstore.Resolve(ctx, srv.URL, "does-not-exist"); err == nil {
		t.Error("expected error for unknown app, got nil")
	}
}

// This agent predates progress reporting. The normal CLI progress handler
// should fall back to unary creation and wait for the start acknowledgement.
type installAgent struct {
	agentpb.UnimplementedWendyContainerServiceServer
	creates, starts atomic.Int32
}

func (a *installAgent) CreateContainer(_ context.Context, r *agentpb.CreateContainerRequest) (*agentpb.CreateContainerResponse, error) {
	a.creates.Add(1)
	if r.GetAppName() != "demo" || r.GetImageName() != "registry.example/demo:1" || r.GetRestartPolicy().GetMode() != agentpb.RestartPolicyMode_UNLESS_STOPPED {
		return nil, errors.New("unexpected installation request")
	}
	return &agentpb.CreateContainerResponse{}, nil
}

func (a *installAgent) StartContainer(r *agentpb.StartContainerRequest, s grpc.ServerStreamingServer[agentpb.RunContainerLayersResponse]) error {
	a.starts.Add(1)
	if r.GetAppName() != "demo" || r.GetRestartPolicy().GetMode() != agentpb.RestartPolicyMode_UNLESS_STOPPED {
		return errors.New("unexpected start request")
	}
	return s.Send(detachedStarted())
}

func TestAppsInstallCommand(t *testing.T) {
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/apps/demo/image" || r.Header.Get("Accept") != "application/json" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"reference":"registry.example/demo:1"}`))
	}))
	defer catalog.Close()
	t.Setenv("WENDY_APPSTORE_API", catalog.URL)
	for _, tc := range []struct {
		name            string
		mirror, noStart bool
	}{
		{"local", false, false}, {"cloud", true, false}, {"no-start", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := new(installAgent)
			startUDSAgentWithOS(t, "linux", func(s *grpc.Server) { agentpb.RegisterWendyContainerServiceServer(s, agent) })
			factory := newDeviceCmd
			if tc.mirror {
				factory = newCloudDeviceCmd
			}
			cmd, _, err := factory().Find([]string{"apps", "install"})
			if err != nil || cmd.Name() != "install" || !cmd.Parent().Hidden {
				t.Fatal("missing hidden apps install command")
			}
			if tc.noStart {
				if err := cmd.Flags().Set("no-start", "true"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.mirror {
				t.Setenv("WENDY_APPSTORE_API", "")
				if err := cmd.Flags().Set("api", catalog.URL+"/"); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd.SetContext(context.WithValue(ctx, watchSessionContextKey{}, struct{}{}))
			output := captureStderr(t, func() { err = cmd.RunE(cmd, []string{"demo"}) })
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := cloudDeviceConfigFromContext(cmd.Context()); ok != tc.mirror {
				t.Fatal("wrong command context")
			}
			wantStarts := int32(1)
			wantMessage := "Installed and started demo."
			if tc.noStart {
				wantStarts = 0
				wantMessage = "Installed demo (not started)."
			}
			if agent.creates.Load() != 1 || agent.starts.Load() != wantStarts || !strings.Contains(output, wantMessage) {
				t.Fatalf("created %d, started %d, output %q", agent.creates.Load(), agent.starts.Load(), output)
			}
		})
	}
}
