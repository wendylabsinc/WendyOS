package projectpush

import (
	"context"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type droppedProbe struct {
	agentpb.WendyContainerServiceClient
}

func (*droppedProbe) QueryChunks(context.Context, *agentpb.QueryChunksRequest, ...grpc.CallOption) (*agentpb.QueryChunksResponse, error) {
	return nil, status.Error(codes.Unavailable, "connection dropped")
}

func missingClient() *fakeContainerClient {
	return &fakeContainerClient{queryFn: func(req *agentpb.QueryChunksRequest) *agentpb.QueryChunksResponse {
		return &agentpb.QueryChunksResponse{MissingHashes: req.GetChunkHashes()}
	}}
}

func TestPushRebindsPreparationToResumedCloudChannel(t *testing.T) {
	t.Setenv(CompressionEnv, "auto")
	service := missingClient()
	next := &grpcclient.AgentConnection{ContainerService: service, IsCloudV2: true}
	original := &grpcclient.AgentConnection{ContainerService: &droppedProbe{}, IsCloudV2: true}
	original.Reconnect = func(context.Context) (*grpcclient.AgentConnection, error) { return next, nil }
	payload := []byte("new application content")
	layers := []Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Blob: payload}}
	var prepared agentpb.WendyContainerServiceClient
	var seen []Snapshot
	options := Options{
		Cache:         Cache(t.TempDir()),
		StrictPrepare: true,
		PrepareFor: func(cs agentpb.WendyContainerServiceClient) PrepareFunc {
			return func(context.Context, []*agentpb.RunContainerLayerHeader) error {
				prepared = cs
				return nil
			}
		},
		Observe: func(snapshot Snapshot) { seen = append(seen, snapshot) },
	}
	got, headers, err := Push(t.Context(), original, layers, options)
	if err != nil || got != next || len(headers) != 1 || prepared != service {
		t.Fatalf("resumed=%t, prepared=%t, headers=%d, err=%v", got == next, prepared == service, len(headers), err)
	}
	if len(seen) != 2 || seen[0].SentBytes != 0 || seen[1].SentBytes != int64(len(payload)) || seen[1].Compressor != chunkupload.Gzip || !seen[1].Prepared {
		t.Fatalf("attempt snapshots = %+v", seen)
	}
}

func TestPushDoesNotRetryStrictPreparationFailure(t *testing.T) {
	conn := &grpcclient.AgentConnection{ContainerService: missingClient()}
	conn.Reconnect = func(context.Context) (*grpcclient.AgentConnection, error) {
		t.Fatal("unexpected reconnect")
		return nil, nil
	}
	cause := status.Error(codes.Unavailable, "image preparation failed")
	_, _, err := Push(t.Context(), conn, nil, Options{StrictPrepare: true, PrepareFor: func(agentpb.WendyContainerServiceClient) PrepareFunc {
		return func(context.Context, []*agentpb.RunContainerLayerHeader) error { return cause }
	}})
	if !errors.Is(err, cause) || status.Code(err) != codes.Unavailable {
		t.Fatalf("missing preparation failure: %v", err)
	}
}

func TestPushChecksCachedImageStorageBeforeWriting(t *testing.T) {
	service := missingClient()
	conn := &grpcclient.AgentConnection{ContainerService: service}
	conn.CacheAgentVersion(&agentpb.GetAgentVersionResponse{ContainerStorage: &agentpb.DiskPartition{TotalBytes: 10, UsedBytes: 9}})
	layers := []Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Blob: []byte("too large")}}
	got, _, err := Push(t.Context(), conn, layers, Options{})
	if err == nil || got != conn || service.chunksWritten.Load() != 0 {
		t.Fatalf("wrote %d chunks, err=%v", service.chunksWritten.Load(), err)
	}
}

func TestDefaultRecoveryRejectsUnverifiedDirectPeerBeforeDial(t *testing.T) {
	c := &grpcclient.AgentConnection{DevicePinKey: "test", Addr: "127.0.0.1:1", IsMTLS: true, CertInfo: &config.CertificateInfo{}}
	if next, err := reconnect(t.Context(), c); next != nil || err == nil {
		t.Fatalf("unexpected recovery: %v", err)
	}
}

func TestStrictPushRequiresPrepareOnEveryAttempt(t *testing.T) {
	service := missingClient()
	next := &grpcclient.AgentConnection{ContainerService: service}
	layers := []Layer{{MediaType: "application/vnd.oci.image.layer.v1.tar", Blob: []byte("payload")}}
	opts := Options{StrictPrepare: true, Cache: Cache(t.TempDir()), Attempt: func(context.Context, agentpb.WendyContainerServiceClient, []Layer, PrepareFunc, Config, func(Snapshot)) ([]*agentpb.RunContainerLayerHeader, error) {
		t.Fatal("started transfer without preparation")
		return nil, nil
	}}
	if _, _, err := Push(t.Context(), next, layers, opts); !errors.Is(err, errMissingPrepare) {
		t.Fatalf("missing factory: %v", err)
	}
	opts.Attempt = nil
	original := &grpcclient.AgentConnection{ContainerService: &droppedProbe{}, Reconnect: func(context.Context) (*grpcclient.AgentConnection, error) { return next, nil }}
	opts.PrepareFor = func(cs agentpb.WendyContainerServiceClient) PrepareFunc {
		if cs == service {
			return nil
		}
		return func(context.Context, []*agentpb.RunContainerLayerHeader) error { return nil }
	}
	got, _, err := Push(t.Context(), original, layers, opts)
	if got != next || !errors.Is(err, errMissingPrepare) || service.chunksWritten.Load() != 0 {
		t.Fatalf("replacement channel=%v writes=%d err=%v", got == next, service.chunksWritten.Load(), err)
	}
	prog := NewProgress()
	if _, err := Upload(t.Context(), service, layers, nil, UploadOptions{StrictPrepare: true, Progress: prog}); !errors.Is(err, errMissingPrepare) || prog.Snapshot().Prepared || service.chunksWritten.Load() != 0 {
		t.Fatalf("direct upload: %+v err=%v", prog.Snapshot(), err)
	}
	if _, headers, err := Push(t.Context(), next, layers, Options{Cache: opts.Cache}); err != nil || len(headers) != 1 || service.chunksWritten.Load() == 0 {
		t.Fatalf("ordinary upload: headers=%d err=%v", len(headers), err)
	}
}
