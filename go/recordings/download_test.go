package recordings_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/recordings"
	"google.golang.org/grpc"
)

type files struct {
	pb.DataServiceClient
	ctx   context.Context
	chunk *pb.DataDownloadChunk
}
type chunks struct {
	grpc.ServerStreamingClient[pb.DataDownloadChunk]
	chunk *pb.DataDownloadChunk
}

func (s *chunks) Recv() (*pb.DataDownloadChunk, error) { return s.chunk, nil }
func (f *files) Download(ctx context.Context, _ *pb.DataDownloadRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.DataDownloadChunk], error) {
	f.ctx = ctx
	return &chunks{chunk: f.chunk}, nil
}

func TestVerifiedDownloadClosesStream(t *testing.T) {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
	meta := recordings.File{Path: "clip", Size: 3, SHA256: digest}
	for _, content := range []string{"abc", "abd"} {
		c := &files{chunk: &pb.DataDownloadChunk{Path: meta.Path, Size: 3, Sha256: digest, Data: []byte(content), Eof: true}}
		var buf bytes.Buffer
		err := recordings.Download(t.Context(), c, "id", meta, 3, &buf)
		if (err == nil) != (content == "abc") || buf.String() != content {
			t.Fatalf("unexpected output %q, %v", buf.String(), err)
		}
		if c.ctx.Err() != context.Canceled {
			t.Fatal("download left a stream open")
		}
	}
}
func TestUnsafeRecordingPathNeverStartsRead(t *testing.T) {
	for _, path := range []string{"..", ".", "../escape", "/absolute", "a/../b"} {
		c := new(files)
		if err := recordings.Download(t.Context(), c, "id", recordings.File{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}, 3, &bytes.Buffer{}); err == nil || c.ctx != nil {
			t.Fatalf("accepted %q", path)
		}
	}
}
