package projectpush

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/chunk"
	"github.com/wendylabsinc/wendy/go/internal/shared/chunkupload"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/grpc"
)

type indexRecorder struct {
	io.Writer
	current, total int64
}

func (r *indexRecorder) ReportChunkIndex(current, total int64, _ float64, _ bool) {
	r.current, r.total = current, total
}

type fakeContainerClient struct {
	agentpb.WendyContainerServiceClient
	queryFn       func(*agentpb.QueryChunksRequest) *agentpb.QueryChunksResponse
	chunksWritten atomic.Int32
}

func (f *fakeContainerClient) QueryChunks(_ context.Context, req *agentpb.QueryChunksRequest, _ ...grpc.CallOption) (*agentpb.QueryChunksResponse, error) {
	return f.queryFn(req), nil
}
func (f *fakeContainerClient) WriteChunks(context.Context, ...grpc.CallOption) (grpc.ClientStreamingClient[agentpb.WriteChunksRequest, agentpb.WriteChunksResponse], error) {
	return &fakeWriteStream{parent: f}, nil
}

type fakeWriteStream struct {
	grpc.ClientStreamingClient[agentpb.WriteChunksRequest, agentpb.WriteChunksResponse]
	parent *fakeContainerClient
}

func (s *fakeWriteStream) Send(*agentpb.WriteChunksRequest) error {
	s.parent.chunksWritten.Add(1)
	return nil
}
func (*fakeWriteStream) CloseAndRecv() (*agentpb.WriteChunksResponse, error) {
	return &agentpb.WriteChunksResponse{}, nil
}

func TestChunkIndexProgressDoesNotReportPartialTotal(t *testing.T) {
	recorder := &indexRecorder{Writer: io.Discard}
	progress := newChunkIndexProgress(recorder)

	progress.startLayer(100)
	progress.addProcessed(100)
	progress.startLayer(0)
	progress.last = time.Time{} // bypass the live-update throttle for this assertion
	progress.addProcessed(50)

	if recorder.current != 150 || recorder.total != 0 {
		t.Fatalf("progress with unknown layer = %d/%d, want 150/unknown", recorder.current, recorder.total)
	}

	progress.finishLayer(0, 50)

	if recorder.current != 150 || recorder.total != 150 {
		t.Fatalf("progress after sizes resolve = %d/%d, want 150/150", recorder.current, recorder.total)
	}
}

func TestResolvedChunkLayerUploadSendsDuplicateHashOnce(t *testing.T) {
	chunkData := []byte("the same content appears twice")
	f, err := os.CreateTemp(t.TempDir(), "duplicate-layer-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(append(append([]byte(nil), chunkData...), chunkData...)); err != nil {
		t.Fatal(err)
	}
	dl := &decompressedLayer{f: f, size: int64(2 * len(chunkData)), diffID: "sha256:duplicate-layer"}
	t.Cleanup(dl.Close)
	h := sha256.Sum256(chunkData)
	resolved := &resolvedChunkLayer{
		header: &agentpb.RunContainerLayerHeader{
			DiffId:      dl.diffID,
			ChunkHashes: [][]byte{h[:], h[:]},
		},
		dl: dl,
		refs: []chunk.Ref{
			{Hash: h, Offset: 0, Len: uint64(len(chunkData))},
			{Hash: h, Offset: uint64(len(chunkData)), Len: uint64(len(chunkData))},
		},
	}
	fake := &fakeContainerClient{
		queryFn: func(req *agentpb.QueryChunksRequest) *agentpb.QueryChunksResponse {
			return &agentpb.QueryChunksResponse{MissingHashes: req.GetChunkHashes()}
		},
	}
	progress := NewProgress()
	if err := resolved.upload(context.Background(), fake, nil, nil, progress, chunkupload.Gzip, nil); err != nil {
		t.Fatal(err)
	}
	if fake.chunksWritten.Load() != 1 {
		t.Fatalf("device received %d copies of one missing hash, want 1", fake.chunksWritten.Load())
	}
	snapshot := progress.Snapshot()
	if snapshot.TotalChunks != 1 || snapshot.MissingChunks != 1 || snapshot.SentChunks != 1 {
		t.Fatalf("progress total/missing/sent = %d/%d/%d, want 1/1/1", snapshot.TotalChunks, snapshot.MissingChunks, snapshot.SentChunks)
	}
	if snapshot.PlannedBytes != int64(len(chunkData)) || snapshot.SentBytes != int64(len(chunkData)) {
		t.Fatalf("progress planned/sent bytes = %d/%d, want %d/%d", snapshot.PlannedBytes, snapshot.SentBytes, len(chunkData), len(chunkData))
	}
}
