package remotebuild_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/remotebuild"
	"google.golang.org/grpc"
)

type host struct {
	pb.WendyContainerServiceClient
	missing bool
	sink    *upload
}

func (h *host) QueryChunks(ctx context.Context, q *pb.QueryChunksRequest, opts ...grpc.CallOption) (*pb.QueryChunksResponse, error) {
	result := &pb.QueryChunksResponse{}
	if h.missing {
		result.MissingHashes = q.GetChunkHashes()
	}
	return result, nil
}
func (h *host) WriteChunks(ctx context.Context, opts ...grpc.CallOption) (grpc.ClientStreamingClient[pb.WriteChunksRequest, pb.WriteChunksResponse], error) {
	h.sink = &upload{ctx: ctx}
	return h.sink, nil
}

type upload struct {
	grpc.ClientStreamingClient[pb.WriteChunksRequest, pb.WriteChunksResponse]
	ctx      context.Context
	data     bytes.Buffer
	finished bool
}

func (u *upload) Send(r *pb.WriteChunksRequest) error {
	digest := sha256.Sum256(r.GetData())
	if !bytes.Equal(digest[:], r.GetHash()) {
		return errors.New("sent chunk under wrong hash")
	}
	_, err := u.data.Write(r.GetData())
	return err
}
func (u *upload) CloseAndRecv() (*pb.WriteChunksResponse, error) {
	u.finished = true
	return &pb.WriteChunksResponse{}, nil
}

func TestPushSkipsPresentChunks(t *testing.T) {
	data := bytes.Repeat([]byte("sample context"), 2048)
	for _, missing := range []bool{false, true} {
		h := &host{missing: missing}
		manifest, err := remotebuild.Push(t.Context(), h, data)
		if err != nil {
			t.Fatal(err)
		}
		if !h.sink.finished || h.sink.ctx.Err() == nil || len(manifest.GetChunkHashes()) == 0 || manifest.GetTotalSize() != int64(len(data)) {
			t.Fatal("transfer did not finish cleanly")
		}
		if missing && !bytes.Equal(h.sink.data.Bytes(), data) || !missing && h.sink.data.Len() != 0 {
			t.Fatalf("missing=%t, transferred=%d", missing, h.sink.data.Len())
		}
	}
}
