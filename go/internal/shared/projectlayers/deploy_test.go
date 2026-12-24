package projectlayers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectready"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type layerService struct {
	agentpb.WendyContainerServiceClient
	probeErr            error
	eof                 bool
	prepared, submitted *agentpb.RunContainerLayersRequest
	runs                int
	hook                string
	streamCtx           context.Context
}

func (s *layerService) QueryChunks(context.Context, *agentpb.QueryChunksRequest, ...grpc.CallOption) (*agentpb.QueryChunksResponse, error) {
	return &agentpb.QueryChunksResponse{}, s.probeErr
}
func (*layerService) QueryLayers(context.Context, *agentpb.QueryLayersRequest, ...grpc.CallOption) (*agentpb.QueryLayersResponse, error) {
	return &agentpb.QueryLayersResponse{}, nil
}
func (s *layerService) PrepareImage(_ context.Context, r *agentpb.RunContainerLayersRequest, _ ...grpc.CallOption) (*agentpb.PrepareImageResponse, error) {
	s.prepared = r
	return &agentpb.PrepareImageResponse{}, nil
}

type startStream struct {
	grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse]
	started bool
}

func (s *startStream) Recv() (*agentpb.RunContainerLayersResponse, error) {
	if !s.started {
		return nil, io.EOF
	}
	s.started = false
	return &agentpb.RunContainerLayersResponse{ResponseType: &agentpb.RunContainerLayersResponse_Started_{Started: &agentpb.RunContainerLayersResponse_Started{}}}, nil
}
func (s *layerService) RunContainer(ctx context.Context, r *agentpb.RunContainerLayersRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.RunContainerLayersResponse], error) {
	s.streamCtx = ctx
	s.submitted = r
	s.runs++
	md, _ := metadata.FromOutgoingContext(ctx)
	s.hook = strings.Join(md.Get(appconfig.PostStartAgentHookMetadataKey), ",")
	return &startStream{started: !s.eof}, nil
}

type containerList struct {
	grpc.ServerStreamingClient[agentpb.ListContainersResponse]
	item *agentpb.AppContainer
}

func (s *containerList) Recv() (*agentpb.ListContainersResponse, error) {
	if s.item == nil {
		return nil, io.EOF
	}
	item := s.item
	s.item = nil
	return &agentpb.ListContainersResponse{Container: item}, nil
}
func (*layerService) ListContainers(context.Context, *agentpb.ListContainersRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[agentpb.ListContainersResponse], error) {
	return &containerList{item: &agentpb.AppContainer{AppName: "Demo", RunningState: agentpb.AppRunningState_RUNNING, FailureCount: 2}}, nil
}

type closeRecorder struct{ closed bool }

func (c *closeRecorder) Close() error { c.closed = true; return nil }
func testConnection(s *layerService) (*grpcclient.AgentConnection, *closeRecorder) {
	closer := new(closeRecorder)
	return &grpcclient.AgentConnection{Host: "192.0.2.33", ContainerService: s, ExtraClosers: []io.Closer{closer}}, closer
}

// Build through the normal export path with a deterministic local OCI fixture.
// No Docker invocation, device, or host cache is needed.
func testImage(t *testing.T) (*appconfig.AppConfig, deploy.Request, Options, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "cache"))
	t.Setenv("WENDY_CONFIG_DIR", root)
	t.Setenv("WENDY_CHUNK_COMPRESSION", "auto")
	t.Setenv(imagebuild.ChunkExportModeEnv, "")
	sig := filepath.Join(root, "image.sig")
	if err := os.WriteFile(sig, []byte("test-signature"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ImageSignaturePathEnv, sig)
	b := imagebuild.New()
	b.Resolve = func(string) (string, error) { return imagebuild.ImageBuilderDocker, nil }
	b.ExportBuilder = func(context.Context, io.Writer) (string, error) { return "test-builder", nil }
	layer := []byte("image content")
	diffID := fmt.Sprintf("sha256:%x", sha256.Sum256(layer))
	b.Export = func(_ context.Context, dir string, args, env []string, stdout, stderr io.Writer) error {
		var layout string
		for _, arg := range args {
			if path, ok := strings.CutPrefix(arg, "type=oci,dest="); ok {
				layout, _, _ = strings.Cut(path, ",compression=")
			}
		}
		if dir != root || layout == "" || !slices.Contains(args, "MODE=test") {
			return errors.New("missing project, image layout or build arguments")
		}
		blobDir := filepath.Join(layout, "blobs", "sha256")
		if err := os.MkdirAll(blobDir, 0700); err != nil {
			return err
		}
		write := func(data []byte) string {
			key := fmt.Sprintf("%x", sha256.Sum256(data))
			if err := os.WriteFile(filepath.Join(blobDir, key), data, 0600); err != nil {
				t.Fatal(err)
			}
			return "sha256:" + key
		}
		layerID := write(layer)
		configID := write([]byte(fmt.Sprintf(`{"rootfs":{"type":"layers","diff_ids":[%q]}}`, layerID)))
		manifestID := write([]byte(fmt.Sprintf(`{"schemaVersion":2,"config":{"digest":%q},"layers":[{"digest":%q,"mediaType":"application/vnd.oci.image.layer.v1.tar","size":%d}]}`, configID, layerID, len(layer))))
		index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[{"digest":%q,"mediaType":"application/vnd.oci.image.manifest.v1+json","platform":{"os":"linux","architecture":"arm64"}}]}`, manifestID)
		return os.WriteFile(filepath.Join(layout, "index.json"), []byte(index), 0600)
	}
	cfg := &appconfig.AppConfig{AppID: "Demo", Hooks: &appconfig.HooksConfig{PostStart: &appconfig.HookCommand{Agent: "device-hook"}}}
	req := deploy.Request{ProjectPath: root, Start: true}
	opts := Options{Builder: b, BuilderName: imagebuild.ImageBuilderDocker, Platform: "linux/arm64", BuildArgs: map[string]string{"MODE": "test"},
		DeployEnv: []string{"TEST=1"}, UserArgs: []string{"demo"}, ReleaseID: "release1", RestartPolicy: &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_ON_FAILURE}}
	return cfg, req, opts, diffID
}

func TestDeployResumesOnReplacementAndPreservesRequest(t *testing.T) {
	cfg, req, opts, diffID := testImage(t)
	dropped := &layerService{probeErr: status.Error(codes.Unavailable, "drop")}
	original, old := testConnection(dropped)
	service := new(layerService)
	fresh, replacement := testConnection(service)
	original.Reconnect = func(context.Context) (*grpcclient.AgentConnection, error) { return fresh, nil }
	got, err := Deploy(t.Context(), original, cfg, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if old.closed || !replacement.closed || dropped.runs != 0 || service.runs != 1 || service.streamCtx.Err() == nil {
		t.Fatalf("original closed=%v replacement closed=%v runs=%d/%d", old.closed, replacement.closed, dropped.runs, service.runs)
	}
	if !got.Started || !got.RunRequested || !got.PushCompleted || got.Receipt.Status != "started" || got.Receipt.App != cfg.AppID || !slices.Equal(got.DiffIDs, []string{diffID}) || got.Hint == nil {
		t.Fatalf("unexpected receipt or progress: %+v", got)
	}
	r := service.submitted
	if r.GetAppName() != cfg.AppID || r.GetImageName() != "demo:latest" || r.GetReleaseId() != opts.ReleaseID || service.hook != "device-hook" || !slices.Equal(r.Env, opts.DeployEnv) || !slices.Equal(r.UserArgs, opts.UserArgs) || !proto.Equal(r.RestartPolicy, opts.RestartPolicy) {
		t.Fatalf("wrong run inputs: %v", r)
	}
	if string(r.ImageSignature) != "test-signature" || !slices.Equal(r.ImageSignature, service.prepared.ImageSignature) || !slices.Equal(r.ImageConfig, service.prepared.ImageConfig) || len(r.Layers) != 1 || len(service.prepared.Layers) != 1 || !proto.Equal(r.Layers[0], service.prepared.Layers[0]) {
		t.Fatal("image input changed after preparation")
	}
}

func TestDeploySeparatesEOFAndFailedReadiness(t *testing.T) {
	for _, earlyEOF := range []bool{false, true} {
		t.Run(fmt.Sprintf("earlyEOF=%v", earlyEOF), func(t *testing.T) {
			cfg, req, opts, _ := testImage(t)
			req.WaitReady = true
			req.ReadinessTimeout = time.Second
			service := &layerService{eof: earlyEOF}
			conn, owner := testConnection(service)
			got, err := Deploy(t.Context(), conn, cfg, req, opts)
			if err == nil || owner.closed || service.runs != 1 || !got.RunRequested || got.Started == earlyEOF {
				t.Fatalf("unexpected startup: %+v, %v", got, err)
			}
			if earlyEOF {
				if got.Receipt.Status != "" {
					t.Fatalf("premature success: %+v", got.Receipt)
				}
			} else if !errors.Is(err, projectready.ErrAppCrashed) || got.Receipt.Status != projectready.StatusCrashed {
				t.Fatalf("readiness failure lost: %+v, %v", got, err)
			}
		})
	}
}

func TestPrepareReleasesLeaseAndCannotReplay(t *testing.T) {
	cfg, req, opts, _ := testImage(t)
	service := new(layerService)
	conn, owner := testConnection(service)
	p, result, err := Prepare(t.Context(), conn, cfg, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	lease, err := imagebuild.AcquireOCILayoutLease(ctx, result.Hint.LayoutDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if _, err := p.Run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(ctx, nil); err == nil || service.runs != 1 {
		t.Fatal("repeated submitted run")
	}
	if err := p.Close(); err != nil || owner.closed {
		t.Fatal("closed original channel")
	}
}

func TestDeployRefusesCreateOnlyAndKeepsFallbackHint(t *testing.T) {
	cfg, req, opts, _ := testImage(t)
	service := &layerService{probeErr: status.Error(codes.Unimplemented, "legacy")}
	conn, owner := testConnection(service)
	req.Start = false
	if got, err := Deploy(t.Context(), conn, cfg, req, opts); err == nil || got.Hint != nil {
		t.Fatal("create-only request entered run path")
	}
	req.Start = true
	got, err := Deploy(t.Context(), conn, cfg, req, opts)
	if status.Code(err) != codes.Unimplemented || got.Hint == nil || got.RunRequested || got.Started || service.runs != 0 || owner.closed {
		t.Fatalf("legacy fallback result: %+v, %v", got, err)
	}
}

func TestDeployStopsBeforeUploadOnUnreadableSignature(t *testing.T) {
	cfg, req, opts, _ := testImage(t)
	t.Setenv(ImageSignaturePathEnv, t.TempDir())
	service := new(layerService)
	conn, owner := testConnection(service)
	got, err := Deploy(t.Context(), conn, cfg, req, opts)
	if err == nil || !strings.Contains(err.Error(), ImageSignaturePathEnv) || got.RunRequested || got.PushCompleted || service.prepared != nil || service.runs != 0 || owner.closed {
		t.Fatalf("signature failure reached upload or run: %+v, %v", got, err)
	}
}

func TestDeployHonorsCancellationBeforeStart(t *testing.T) {
	cfg, req, opts, _ := testImage(t)
	service := new(layerService)
	conn, owner := testConnection(service)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts.Push.Observe = func(projectpush.Snapshot) { cancel() }
	got, err := Deploy(ctx, conn, cfg, req, opts)
	if !errors.Is(err, context.Canceled) || !got.PushCompleted || got.RunRequested || service.runs != 0 || owner.closed {
		t.Fatalf("cancelled run: %+v, %v", got, err)
	}
}
