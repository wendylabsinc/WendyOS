//go:build darwin || linux

package remotehost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/agent/delivery"
	"github.com/wendylabsinc/wendy/go/internal/agent/services"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/testutil/deliverypki"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	v2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

// The build engine is the only external step in this loopback fixture. The
// clients perform normal TLS authentication, chunk upload and grant admission.
type fixtureBuilder struct {
	v2.UnimplementedWendyBuildServiceServer
	pb.UnimplementedWendyContainerServiceServer
	specs                 chan *v2.BuildSpec
	capabilities, uploads atomic.Int32
	omitReceipt           bool
}

func (b *fixtureBuilder) GetBuildCapabilities(context.Context, *v2.GetBuildCapabilitiesRequest) (*v2.GetBuildCapabilitiesResponse, error) {
	b.capabilities.Add(1)
	return &v2.GetBuildCapabilitiesResponse{BuilderEnabled: true, BuildkitAvailable: true, NativePlatforms: []string{"linux/arm64"}, ChunkDelivery: true, AuthorizedDelivery: true, MultiTargetDelivery: true}, nil
}

func (b *fixtureBuilder) QueryChunks(_ context.Context, req *pb.QueryChunksRequest) (*pb.QueryChunksResponse, error) {
	return &pb.QueryChunksResponse{MissingHashes: req.GetChunkHashes()}, nil
}

func (b *fixtureBuilder) WriteChunks(stream grpc.ClientStreamingServer[pb.WriteChunksRequest, pb.WriteChunksResponse]) error {
	var size int
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		size += len(chunk.GetData())
	}
	if size == 0 {
		return errors.New("empty build context")
	}
	b.uploads.Add(1)
	return stream.SendAndClose(&pb.WriteChunksResponse{})
}

func (b *fixtureBuilder) BuildImage(stream grpc.BidiStreamingServer[v2.BuildImageRequest, v2.BuildImageProgress]) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	spec := req.GetSpec()
	b.specs <- spec
	if err := stream.Send(&v2.BuildImageProgress{Event: &v2.BuildImageProgress_LogLine{LogLine: "build output"}}); err != nil {
		return err
	}
	result := &v2.BuildImageResult{}
	if !b.omitReceipt {
		for _, target := range pushTargets(spec) {
			result.Deliveries = append(result.Deliveries, &v2.DeliveryResult{AssetUuid: target.GetAssetUuid(), Delivered: true})
		}
	}
	return stream.Send(&v2.BuildImageProgress{Event: &v2.BuildImageProgress_Result{Result: result}})
}

type fixtureTarget struct {
	v2.UnimplementedWendyProvisioningServiceServer
	pb.UnimplementedWendyAgentServiceServer
	id, principal, os    string
	connectAnother       func() *grpcclient.AgentConnection
	identities, versions atomic.Int32
}

func (s *fixtureTarget) IsProvisioned(context.Context, *v2.IsProvisionedRequest) (*v2.IsProvisionedResponse, error) {
	s.identities.Add(1)
	return &v2.IsProvisionedResponse{ResponseType: &v2.IsProvisionedResponse_Provisioned{Provisioned: &v2.ProvisionedResponse{PrincipalUri: s.principal, AssetUuid: s.id}}}, nil
}
func (s *fixtureTarget) GetAgentVersion(context.Context, *pb.GetAgentVersionRequest) (*pb.GetAgentVersionResponse, error) {
	s.versions.Add(1)
	return &pb.GetAgentVersionResponse{Os: s.os}, nil
}

func connectedProject(t *testing.T, omitReceipt bool) (*grpcclient.AgentConnection, deploy.Request, Options, *fixtureBuilder, *fixtureTarget) {
	t.Helper()
	f, operator := newBuildAuthorizationFixture(t)
	engine := &fixtureBuilder{specs: make(chan *v2.BuildSpec, 4), omitReceipt: omitReceipt}
	worker := delivery.NewManager(t.TempDir(), "localhost:5000/", func() (string, string) { return f.Builder.PEM, f.Chain })
	t.Cleanup(worker.Close)
	builder := connectBuildAuthorizationAgent(t, f, operator, f.Builder, func(s *grpc.Server) {
		v2.RegisterWendyBuildDeliveryServiceServer(s, services.NewBuildDeliveryService(worker.Get, absentDeliveryImage{}))
		v2.RegisterWendyBuildServiceServer(s, engine)
		pb.RegisterWendyContainerServiceServer(s, engine)
	})
	agent := &fixtureTarget{id: f.TargetID.UUID().String(), principal: deliverypki.TargetPrincipal, os: "darwin"}
	agent.connectAnother = func() *grpcclient.AgentConnection {
		const extraID = "55555555-5555-4555-8555-555555555555"
		other := &fixtureTarget{id: extraID, principal: "spiffe://wendy.sh/tenant/" + deliverypki.Tenant + "/device/" + extraID, os: "linux"}
		credential := f.Mint(t, other.principal)
		manager := delivery.NewManager(t.TempDir(), "localhost:5000/", func() (string, string) { return credential.PEM, f.Chain })
		t.Cleanup(manager.Close)
		return connectBuildAuthorizationAgent(t, f, operator, credential, func(s *grpc.Server) {
			pb.RegisterWendyAgentServiceServer(s, other)
			v2.RegisterWendyProvisioningServiceServer(s, other)
			v2.RegisterWendyBuildDeliveryServiceServer(s, services.NewBuildDeliveryService(manager.Get, absentDeliveryImage{}))
		})
	}
	manager := f.Manager(t)
	target := connectBuildAuthorizationAgent(t, f, operator, f.Target, func(s *grpc.Server) {
		pb.RegisterWendyAgentServiceServer(s, agent)
		v2.RegisterWendyProvisioningServiceServer(s, agent)
		v2.RegisterWendyBuildDeliveryServiceServer(s, services.NewBuildDeliveryService(manager.Get, absentDeliveryImage{}))
	})
	request := deploy.Request{ProjectPath: t.TempDir(), Progress: &bytes.Buffer{}}
	if err := os.WriteFile(filepath.Join(request.ProjectPath, "Dockerfile.generated"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := Options{Host: "builder", AppID: "MyApp", Platform: "linux/arm64", Dockerfile: "Stagefile", Chunking: "force", Args: map[string]string{"VERSION": "one"},
		Connect: func(_ context.Context, name string) (*grpcclient.AgentConnection, error) {
			if name != "builder" {
				t.Fatalf("unexpected host %q", name)
			}
			return builder, nil
		},
		Prepare: func(_ context.Context, dir, name string) (string, error) {
			if dir != request.ProjectPath || name != "Stagefile" {
				t.Fatalf("wrong build request: %s, %s", dir, name)
			}
			return "Dockerfile.generated", nil
		},
	}
	return target, request, opts, engine, agent
}

func TestBuildDeliversVerifiedImage(t *testing.T) {
	target, request, opts, engine, agent := connectedProject(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	image, err := Build(ctx, target, request, opts)
	if err != nil {
		t.Fatal(err)
	}
	if image != "localhost:5555/myapp:latest" || request.Progress.(*bytes.Buffer).String() != "build output\n" {
		t.Fatalf("image=%s, output=%s", image, request.Progress)
	}
	spec := <-engine.specs
	dest := spec.GetPushTarget()
	file := spec.GetDockerfileBuild()
	if file.GetDockerfile() != "Dockerfile.generated" || file.GetBuildArgs()["VERSION"] != "one" ||
		dest.GetAssetUuid() != agent.id || dest.GetRepository() != "myapp:latest" ||
		dest.GetDeliverySession() == "" || dest.GetDeliveryAuthorizationJws() == "" ||
		spec.GetContext().GetTotalSize() == 0 || spec.GetChunking() != v2.ChunkingMode_CHUNKING_MODE_FORCE {
		t.Fatal("submitted image lost the selected build inputs or delivery grant")
	}
	if engine.capabilities.Load() != 1 || engine.uploads.Load() != 1 || agent.identities.Load() != 1 || agent.versions.Load() != 1 {
		t.Fatal("single build duplicated host negotiation, transfer or target lookup")
	}
	if _, err := target.AgentService.GetAgentVersion(ctx, &pb.GetAgentVersionRequest{}); err != nil {
		t.Fatalf("target was closed: %v", err)
	}
}

func TestBuildRejectsMissingReceiptBeforeDeploy(t *testing.T) {
	target, request, opts, _, _ := connectedProject(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := BuildFleet(ctx, target, request, opts, Fleet{Deploy: func(context.Context, *grpcclient.AgentConnection, string) error {
		t.Fatal("started a stale mutable image without a receipt")
		return nil
	}})
	if err == nil || !strings.Contains(err.Error(), "could not be delivered to the device") || !strings.Contains(err.Error(), "no delivery result") {
		t.Fatalf("unexpected delivery error: %v", err)
	}
}

func TestServicesReuseNegotiationButIssueSeparateGrants(t *testing.T) {
	target, request, opts, engine, agent := connectedProject(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session, err := OpenServices(ctx, target, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	results := make(chan error, 2)
	for _, repo := range []string{"app-api", "app-web"} {
		go func() { results <- session.Build(ctx, request.ProjectPath, repo, "Dockerfile.generated", nil, nil) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if engine.capabilities.Load() != 1 || agent.identities.Load() != 1 || agent.versions.Load() != 1 || engine.uploads.Load() != 2 {
		t.Fatal("service group repeated negotiation or skipped a build")
	}
	seen := map[string]string{}
	for range 2 {
		spec := <-engine.specs
		grant := spec.GetPushTarget().GetDeliverySession()
		if spec.GetPushTarget().GetRepository() != spec.GetAppId()+":latest" || grant == "" {
			t.Fatal("service has no repository-bound grant")
		}
		seen[spec.GetAppId()] = grant
	}
	if len(seen) != 2 || seen["app-api"] == seen["app-web"] {
		t.Fatal("services reused a grant or context directory")
	}
}

func TestFleetBuildContinuesAfterPrimaryStartFailure(t *testing.T) {
	target, request, opts, engine, agent := connectedProject(t, false)
	other := agent.connectAnother()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	startErr := errors.New("start refused")
	var checked bool
	outcomes, err := BuildFleet(ctx, target, request, opts, Fleet{
		Names: []string{"other"},
		Connect: func(_ context.Context, name string) (*grpcclient.AgentConnection, error) {
			if name != "other" {
				t.Fatalf("connecting to wrong device %q", name)
			}
			return other, nil
		},
		Check: func(_ context.Context, name string, conn *grpcclient.AgentConnection) error {
			if name != "other" || conn != other || engine.uploads.Load() != 0 {
				t.Fatal("fleet preflight did not precede context transfer")
			}
			checked = true
			return nil
		},
		Deploy: func(_ context.Context, conn *grpcclient.AgentConnection, image string) error {
			if conn == target && image == "localhost:5555/myapp:latest" {
				return startErr
			}
			if conn != other || image != "localhost:5000/myapp:latest" {
				t.Fatalf("wrong device or image: %q", image)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !checked || len(outcomes) != 2 || !errors.Is(outcomes[0].Err, startErr) || outcomes[1].Err != nil || outcomes[1].Name != "other" {
		t.Fatalf("wrong outcomes: %+v", outcomes)
	}
	spec := <-engine.specs
	targets := spec.GetPushTargets()
	if engine.uploads.Load() != 1 || spec.GetPushTarget() != nil || len(targets) != 2 || targets[0].GetDeliverySession() == targets[1].GetDeliverySession() {
		t.Fatal("expected one negotiated build and two distinct grants")
	}
}
