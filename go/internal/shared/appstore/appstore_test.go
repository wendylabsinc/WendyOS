package appstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

func TestResolveEscapesAppIDAndRejectsInvalidResults(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"unknown", 404, "", "not in the AppStore"},
		{"empty reference", 200, `{"reference":" "}`, "no image reference"},
		{"invalid JSON", 200, "{", "parsing AppStore response"},
		{"server error", 503, strings.Repeat("x", 512) + "omitted", "status 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.EscapedPath() != "/v1/apps/a%2Fb%3Fc/image" {
					t.Errorf("unexpected path: %s", r.URL.EscapedPath())
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := Resolve(t.Context(), srv.URL+"/", "a/b?c")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "omitted") {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

type service struct {
	pb.WendyContainerServiceClient
	createErr error
	created   *pb.CreateContainerRequest
	startCtx  context.Context
	silent    bool
}

func (s *service) CreateContainer(_ context.Context, r *pb.CreateContainerRequest, _ ...grpc.CallOption) (*pb.CreateContainerResponse, error) {
	s.created = r
	return &pb.CreateContainerResponse{}, s.createErr
}

func (s *service) StartContainer(ctx context.Context, _ *pb.StartContainerRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.RunContainerLayersResponse], error) {
	s.startCtx = ctx
	return &stream{silent: s.silent}, nil
}

type stream struct {
	grpc.ServerStreamingClient[pb.RunContainerLayersResponse]
	silent bool
}

func (s *stream) Recv() (*pb.RunContainerLayersResponse, error) {
	if s.silent {
		return nil, io.EOF
	}
	return &pb.RunContainerLayersResponse{ResponseType: &pb.RunContainerLayersResponse_Started_{Started: &pb.RunContainerLayersResponse_Started{}}}, nil
}

func TestInstallRequiresStartAcknowledgement(t *testing.T) {
	for _, silent := range []bool{true, false} {
		agent := &service{silent: silent}
		err := Install(t.Context(), agent, "demo", Image{AppID: "catalog-name", Reference: "example:1"}, InstallOptions{})
		if agent.created.GetAppName() != "demo" || agent.created.GetImageName() != "example:1" {
			t.Fatalf("unexpected creation request: %v", agent.created)
		}
		if (err != nil) != silent || silent && !strings.Contains(err.Error(), "starting demo") {
			t.Fatalf("silent %t: %v", silent, err)
		}
		if agent.startCtx == nil || agent.startCtx.Err() == nil {
			t.Fatal("start stream left open")
		}
	}
}

func TestInstallStopsOnFailureOrCancellation(t *testing.T) {
	refused := errors.New("creation refused")
	agent := &service{createErr: refused}
	image := Image{Reference: "example:1"}
	if err := Install(t.Context(), agent, "demo", image, InstallOptions{}); !errors.Is(err, refused) || agent.startCtx != nil {
		t.Fatalf("unexpected failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := InstallOptions{Create: func(context.Context, pb.WendyContainerServiceClient, *pb.CreateContainerRequest) error {
		cancel()
		return nil
	}}
	if err := Install(ctx, agent, "demo", image, opts); !errors.Is(err, context.Canceled) || agent.startCtx != nil {
		t.Fatalf("unexpected cancellation: %v", err)
	}
}
