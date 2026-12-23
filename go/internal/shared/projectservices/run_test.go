package projectservices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectcheck"
	"github.com/wendylabsinc/wendy/go/internal/stagefile"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type testAgent struct {
	pb.WendyContainerServiceClient
	events, owners, hooks []string
	creates               []*pb.CreateContainerRequest
	refuse, interrupt     string
	cancel                context.CancelFunc
}

func (a *testAgent) connection() *grpcclient.AgentConnection {
	conn := &grpcclient.AgentConnection{ContainerService: a, Host: "agent.invalid", IsMTLS: true}
	conn.CacheAgentVersion(&pb.GetAgentVersionResponse{Os: "linux", CpuArchitecture: "amd64", DeviceType: proto.String("jetson-agx-orin")})
	return conn
}

func (a *testAgent) ValidateContainer(ctx context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.ValidateContainerResponse, error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	a.owners = append(a.owners, md.Get(appconfig.NamespaceOwnerMetadataKey)...)
	a.events = append(a.events, "validate "+r.AppName)
	if a.cancel != nil {
		a.cancel()
		return nil, ctx.Err()
	}
	if r.AppName == a.refuse {
		return nil, status.Error(codes.FailedPrecondition, "missing entitlement")
	}
	return &pb.ValidateContainerResponse{}, nil
}

func (a *testAgent) CreateContainer(_ context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.CreateContainerResponse, error) {
	a.events = append(a.events, "create "+r.AppName)
	a.creates = append(a.creates, r)
	return &pb.CreateContainerResponse{}, nil
}

func (a *testAgent) StartContainer(ctx context.Context, r *pb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	md, _ := metadata.FromOutgoingContext(ctx)
	a.hooks = append(a.hooks, md.Get(appconfig.PostStartAgentHookMetadataKey)...)
	a.events = append(a.events, "start "+r.AppName)
	return &startResponse{a: a, name: r.AppName}, nil
}

type startResponse struct {
	grpc.ServerStreamingClient[pb.RunContainerLayersResponse]
	a    *testAgent
	name string
}

func (s *startResponse) Recv() (*pb.RunContainerLayersResponse, error) {
	if s.a.interrupt == s.name {
		return nil, io.EOF
	}
	s.a.events = append(s.a.events, "ack "+s.name)
	return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
}

func fixture(t *testing.T, text string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func testOptions() Options {
	return Options{
		RequireRegistryAuth: func(context.Context, *grpcclient.AgentConnection) error { return nil },
		RegistryPort:        func(string) int { return 5000 },
		ResolveDockerfile: func(dir, file string, interactive bool, gpu string, _ ...stagefile.Option) (string, error) {
			if interactive {
				return "", errors.New("unexpected prompt")
			}
			return "Dockerfile", nil
		},
	}
}

func TestComposeMixedImagesAndCompanion(t *testing.T) {
	root := fixture(t, `
services:
  web:
    depends_on: [db]
    build:
      context: .
      dockerfile: Dockerfile
      args: {REGION: local}
    command: [python3, -c, "print('hello world')"]
    restart: on-failure
    environment: {A: compose, B: compose}
  db:
    image: redis
`)
	manifest := `{"appId":"group","env":{"A":"app","C":"app"},"services":{"web":{"env":{"B":"service"},"hooks":{"postStart":{"agent":"on-device"}}}}}`
	if err := os.WriteFile(filepath.Join(root, "wendy.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &testAgent{}
	opts := testOptions()
	opts.ResolveGPUArchForDirs = func(_ context.Context, dirs []string, _ string, _ *grpcclient.AgentConnection) string {
		if !slices.Equal(dirs, []string{root}) {
			t.Fatalf("GPU contexts %v", dirs)
		}
		return "sm_87"
	}
	opts.PrepareDockerBuildFile = func(dir, file, gpu string, _ ...stagefile.Option) (string, error) {
		if dir != root || file != "Dockerfile" || gpu != "sm_87" {
			t.Fatalf("build file %s %s %s", dir, file, gpu)
		}
		return "prepared", nil
	}
	var built string
	opts.BuildAndPushImageForAgent = func(_ context.Context, _ *grpcclient.AgentConnection, port int, osName, builder, dir, repo, platform, file string, args map[string]string, key string, stream, log io.Writer) error {
		if dir != root || file != "prepared" || platform != "linux/amd64" || port != 5000 || key != repo || osName != "linux" || args["REGION"] != "local" || args["WENDY_PLATFORM"] != "nvidia-jetson" || args["WENDY_DEBUG"] != "true" {
			return fmt.Errorf("unexpected build %s %q %s %s %v", repo, file, platform, dir, args)
		}
		built = repo
		return nil
	}
	opts.AfterStart = func(_ context.Context, _ *grpcclient.AgentConnection, _ deploy.Request, id string, _ *pb.AppContainer, configs ...*appconfig.AppConfig) (deploy.Receipt, error) {
		if id != "group" || len(configs) != 3 || configs[2].ServiceName != "web" {
			t.Fatalf("endpoint configs %+v", configs)
		}
		return deploy.Receipt{App: id, Status: "started", URL: "http://agent.invalid"}, nil
	}
	progress := new(bytes.Buffer)
	result, err := Run(t.Context(), a.connection(), nil, deploy.Request{ProjectPath: root, Start: true, Debug: true, Progress: progress}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "started" || result.URL == "" || !strings.Contains(progress.String(), "Service web started.") {
		t.Fatalf("receipt %+v, progress %q", result, progress)
	}
	want := []string{"validate group_db", "validate group_web", "create group_db", "start group_db", "ack group_db", "create group_web", "start group_web", "ack group_web"}
	if !slices.Equal(a.events, want) || !slices.Equal(a.owners, []string{"group_db", "group_db"}) || !slices.Equal(a.hooks, []string{"on-device"}) {
		t.Fatalf("events %v, owners %v, hooks %v", a.events, a.owners, a.hooks)
	}
	db, web := a.creates[0], a.creates[1]
	if db.ImageName != "docker.io/library/redis:latest" || built != strings.ToLower(filepath.Base(root))+"-web" || web.ImageName != "localhost:5000/"+built+":latest" {
		t.Fatalf("images %s %s built %s", db.ImageName, web.ImageName, built)
	}
	if !slices.Equal(web.Env, []string{"A=compose", "B=service", "C=app"}) || web.Cmd != "python3" || !slices.Equal(web.UserArgs, []string{"-c", "print('hello world')"}) || web.RestartPolicy.GetMode() != pb.RestartPolicyMode_ON_FAILURE {
		t.Fatalf("web configuration %+v", web)
	}
}

func TestGroupStopsOnRefusalCancellationOrMissingAcknowledgement(t *testing.T) {
	for _, kind := range []string{"refusal", "cancel", "ack", "auth"} {
		t.Run(kind, func(t *testing.T) {
			root := fixture(t, "services:\n  db: {image: redis}\n  web: {image: nginx, depends_on: [db]}\n")
			db := strings.ToLower(filepath.Base(root)) + "_db"
			a := &testAgent{}
			opts := testOptions()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantCreates := 0
			switch kind {
			case "refusal":
				a.refuse = strings.ToLower(filepath.Base(root)) + "_web"
			case "cancel":
				a.cancel = cancel
			case "ack":
				a.interrupt = db
				wantCreates = 1
			case "auth":
				opts.RequireRegistryAuth = func(context.Context, *grpcclient.AgentConnection) error { return errors.New("missing credentials") }
			}
			_, err := Run(ctx, a.connection(), nil, deploy.Request{ProjectPath: root, Start: true}, opts)
			if err == nil || len(a.creates) != wantCreates {
				t.Fatalf("error %v, events %v", err, a.events)
			}
			if kind == "cancel" && (!errors.Is(err, context.Canceled) || len(a.events) != 1) {
				t.Fatalf("cancel error %v, events %v", err, a.events)
			}
			if kind == "auth" && len(a.events) != 0 {
				t.Fatalf("unauthenticated RPCs %v", a.events)
			}
		})
	}
}

type testRemote struct {
	mu     sync.Mutex
	repos  []string
	failed bool
	closed bool
}

func (r *testRemote) Build(_ context.Context, dir, repo, file string, _, _ io.Writer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if file != "Dockerfile" || repo != "group-"+filepath.Base(dir) {
		return fmt.Errorf("unexpected remote inputs %q %q %q", dir, repo, file)
	}
	r.repos = append(r.repos, repo)
	if r.failed {
		return errors.New("build failed")
	}
	return nil
}
func (r *testRemote) Close() error { r.closed = true; return nil }

func TestRemoteSubsetCreateOnly(t *testing.T) {
	cache := t.TempDir()
	for _, env := range []string{"HOME", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(env, cache)
	}
	path := func(service, device string) string {
		path, err := projectcheck.DeployFingerprintPath("group/svc/"+service, device)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	app := &appconfig.AppConfig{
		AppID: "group", RestartPolicy: "unless-stopped", Env: map[string]string{"A": "app"},
		Services: map[string]*appconfig.ServiceConfig{
			"db":    {Context: "db"},
			"web":   {Context: "web", DependsOn: []string{"db"}, Env: map[string]string{"A": "service"}},
			"other": {Context: "other"},
		},
	}
	for _, fail := range []bool{false, true} {
		a := &testAgent{}
		// The old local layers remain on the device even after the remote
		// builder replaces the tag. A later local build must ignore their record.
		for name := range app.Services {
			for _, device := range []string{"default", "other-device"} {
				if err := os.WriteFile(path(name, device), []byte(`{"inputHash":"local","layerDiffIds":["sha256:old"]}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		remote := &testRemote{failed: fail}
		opts := testOptions()
		opens := 0
		opts.OpenRemote = func(_ context.Context, _ *grpcclient.AgentConnection, platform string, args map[string]string) (Remote, error) {
			if platform != "linux/amd64" || args["WENDY_PLATFORM"] != "nvidia-jetson" {
				t.Fatal("missing device hints")
			}
			opens++
			return remote, nil
		}
		result, err := Run(t.Context(), a.connection(), app, deploy.Request{ProjectPath: t.TempDir(), Service: "web"}, opts)
		for name := range app.Services {
			for _, device := range []string{"default", "other-device"} {
				_, err := os.Stat(path(name, device))
				if device == "default" && name != "other" {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("stale fingerprint for %s after remote attempt (failed=%v): %v", name, fail, err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
		}
		slices.Sort(remote.repos)
		if opens != 1 || !remote.closed || !slices.Equal(remote.repos, []string{"group-db", "group-web"}) {
			t.Fatalf("remote session %+v", remote)
		}
		if fail {
			if err == nil || !strings.Contains(err.Error(), "service db: build failed\nservice web: build failed") || len(a.events) != 0 {
				t.Fatalf("build failure: %v events %v", err, a.events)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != "created" || result.Readiness != "not_checked" || !slices.Equal(a.events, []string{"validate group_db", "validate group_web", "create group_db", "create group_web"}) {
			t.Fatalf("receipt %+v, events %v", result, a.events)
		}
		if !slices.Equal(a.creates[1].Env, []string{"A=service"}) || a.creates[1].RestartPolicy.GetMode() != pb.RestartPolicyMode_UNLESS_STOPPED {
			t.Fatalf("bad request %+v", a.creates[1])
		}
	}
}

func TestUnsupportedReadinessAndUnauthenticatedSessionsFailEarly(t *testing.T) {
	a := &testAgent{}
	conn := a.connection()
	for _, request := range []deploy.Request{{WaitReady: true, Start: true}, {Service: "db"}, {ReadinessTimeout: 1}} {
		request.ProjectPath = t.TempDir()
		if _, err := Run(t.Context(), conn, nil, request, testOptions()); err == nil {
			t.Fatal("invalid request accepted")
		}
	}
	conn.NoSavedIdentity, conn.IsMTLS = true, false
	if _, err := Run(t.Context(), conn, nil, deploy.Request{ProjectPath: t.TempDir()}, testOptions()); err == nil || !strings.Contains(err.Error(), "authenticated") {
		t.Fatalf("unverified connection: %v", err)
	}
	if len(a.events) != 0 {
		t.Fatalf("unexpected RPCs %v", a.events)
	}
}

func TestRunRejectsInvalidServiceContextsBeforeBuild(t *testing.T) {
	for _, path := range []string{"", "../sibling", t.TempDir()} {
		app := &appconfig.AppConfig{AppID: "group", Services: map[string]*appconfig.ServiceConfig{"web": {Context: path}}}
		a := &testAgent{}
		opts := testOptions()
		opts.ResolveDockerfile = func(string, string, bool, string, ...stagefile.Option) (string, error) {
			t.Error("resolved invalid build context")
			return "Dockerfile", nil
		}
		opts.BuildAndPushImageForAgent = func(context.Context, *grpcclient.AgentConnection, int, string, string, string, string, string, string, map[string]string, string, io.Writer, io.Writer) error {
			t.Error("built invalid context")
			return nil
		}
		for _, remote := range []bool{false, true} {
			if remote {
				opts.OpenRemote = func(context.Context, *grpcclient.AgentConnection, string, map[string]string) (Remote, error) {
					t.Error("opened remote session for invalid context")
					return &testRemote{}, nil
				}
			}
			_, err := Run(t.Context(), a.connection(), app, deploy.Request{ProjectPath: t.TempDir()}, opts)
			if err == nil || !strings.Contains(err.Error(), "context") || len(a.events) > 0 {
				t.Fatalf("context %q remote=%v: error=%v events=%v", path, remote, err, a.events)
			}
		}
	}
}

func TestComposeReceiptMatchesCreatedApp(t *testing.T) {
	for _, kind := range []string{"single", "multiple", "companion"} {
		t.Run(kind, func(t *testing.T) {
			manifest := "services:\n  web: {image: nginx}\n"
			if kind == "multiple" {
				manifest += "  db: {image: redis}\n"
			}
			root := fixture(t, manifest)
			if kind == "companion" {
				if err := os.WriteFile(filepath.Join(root, "wendy.json"), []byte(`{"appId":"group"}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, start := range []bool{false, true} {
				a := &testAgent{}
				opts := testOptions()
				var startedID string
				opts.AfterStart = func(_ context.Context, _ *grpcclient.AgentConnection, _ deploy.Request, id string, _ *pb.AppContainer, _ ...*appconfig.AppConfig) (deploy.Receipt, error) {
					startedID = id
					return deploy.Receipt{App: id, Status: "started"}, nil
				}
				got, err := Run(t.Context(), a.connection(), nil, deploy.Request{ProjectPath: root, Start: start}, opts)
				if err != nil || len(a.creates) == 0 {
					t.Fatalf("start=%v: error=%v events=%v", start, err, a.events)
				}
				for _, create := range a.creates {
					var cfg appconfig.AppConfig
					if err := json.Unmarshal(create.AppConfig, &cfg); err != nil {
						t.Fatal(err)
					}
					if cfg.AppID == "" || got.App != cfg.AppID || (start && startedID != cfg.AppID) || (!start && startedID != "") {
						t.Fatalf("start=%v: created=%q receipt=%+v afterStart=%q", start, cfg.AppID, got, startedID)
					}
				}
			}
		})
	}
}
