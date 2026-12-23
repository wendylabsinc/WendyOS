package commands

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
)

type resumeDataClient struct {
	pb.DataServiceClient
	beforeLast func()
	replies    []*pb.DataDownloadChunk
	offset     int64
	ctx        context.Context
}

func (c *resumeDataClient) Download(ctx context.Context, req *pb.DataDownloadRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.DataDownloadChunk], error) {
	c.ctx, c.offset = ctx, req.Offset
	return &resumeDownloadStream{replies: c.replies, beforeLast: c.beforeLast}, nil
}

type resumeDownloadStream struct {
	grpc.ServerStreamingClient[pb.DataDownloadChunk]
	beforeLast func()
	replies    []*pb.DataDownloadChunk
}

func (s *resumeDownloadStream) Recv() (*pb.DataDownloadChunk, error) {
	if len(s.replies) == 0 {
		return nil, io.EOF
	}
	if len(s.replies) == 1 && s.beforeLast != nil {
		s.beforeLast()
	}
	c := s.replies[0]
	s.replies = s.replies[1:]
	return c, nil
}

func TestDownloadOneRejectsInvalidChunkBeforeWritingAndResumes(t *testing.T) {
	const name = "sample.bin"
	const payload = "abcdef"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	chunk := func(offset int64, part string, final bool) *pb.DataDownloadChunk {
		return &pb.DataDownloadChunk{Path: name, Size: int64(len(payload)), Sha256: digest, Offset: offset, Data: []byte(part), Eof: final}
	}
	for _, tc := range []struct {
		name   string
		change func(*pb.DataDownloadChunk)
	}{
		{"path", func(c *pb.DataDownloadChunk) { c.Path = "other.bin" }},
		{"size", func(c *pb.DataDownloadChunk) { c.Size++ }},
		{"checksum", func(c *pb.DataDownloadChunk) { c.Sha256 = fmt.Sprintf("%x", sha256.Sum256(nil)) }},
		{"missing metadata", func(c *pb.DataDownloadChunk) { c.Path = ""; c.Size = 0; c.Sha256 = "" }},
		{"gap", func(c *pb.DataDownloadChunk) { c.Offset++ }},
		{"overlap", func(c *pb.DataDownloadChunk) { c.Offset-- }},
		{"overrun", func(c *pb.DataDownloadChunk) { c.Data = []byte("efg") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, name)
			if err := os.WriteFile(path, []byte("ab"), 0600); err != nil {
				t.Fatal(err)
			}
			invalid := chunk(4, "ef", true)
			tc.change(invalid)
			client := &resumeDataClient{replies: []*pb.DataDownloadChunk{chunk(2, "cd", false), invalid}}
			run := func() error {
				return downloadOne(t.Context(), client, "episode", root, name, int64(len(payload)), digest)
			}
			if err := run(); err == nil {
				t.Fatal("accepted invalid reply")
			}
			if client.offset != 2 || client.ctx.Err() != context.Canceled {
				t.Fatalf("initial offset %d or leaked RPC", client.offset)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "abcd" {
				t.Fatalf("bad prefix %q, %v", got, err)
			}
			client.replies = []*pb.DataDownloadChunk{chunk(4, "ef", false), chunk(6, "", true)}
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if client.offset != 4 {
				t.Fatalf("resume offset = %d", client.offset)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != payload {
				t.Fatalf("completed file %q, %v", got, err)
			}
		})
	}
}

func TestDownloadOneDiscardsCorruptPrefixAfterResume(t *testing.T) {
	root := t.TempDir()
	const name = "sample.bin"
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("ab"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("xyz")))
	client := &resumeDataClient{replies: []*pb.DataDownloadChunk{{Path: name, Size: 3, Sha256: digest, Offset: 2, Data: []byte("z"), Eof: true}}}
	if err := downloadOne(t.Context(), client, "episode", root, name, 3, digest); err == nil {
		t.Fatal("accepted incorrect staged prefix")
	}
	if got, err := os.ReadFile(path); err != nil || len(got) != 0 {
		t.Fatalf("corrupt staged file was retained: %q, %v", got, err)
	}
}

func TestDownloadEpisodeExcludesCompetingResume(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "nested", "episode")
	stage := destination + ".partial"
	const payload = "abcdef"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	manifest := func(data string) []byte {
		return []byte(fmt.Sprintf(`{"files":[{"path":"sample.bin","size":%d,"sha256":"%x"}]}`, len(data), sha256.Sum256([]byte(data))))
	}
	assertContents := func(dir, name, want string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %q, want %q, err=%v", name, got, want, err)
		}
	}
	compete := func() error {
		_, err := downloadEpisode(t.Context(), &resumeDataClient{}, "short", destination, stage, manifest("x"))
		return err
	}
	contended := false
	client := &resumeDataClient{
		replies: []*pb.DataDownloadChunk{
			{Path: "sample.bin", Size: 6, Sha256: digest, Data: []byte("abc")},
			{Path: "sample.bin", Size: 6, Sha256: digest, Offset: 3, Data: []byte("def"), Eof: true},
		},
		beforeLast: func() {
			// The shorter transfer would discard the first transfer's prefix.
			assertContents(stage, "sample.bin", "abc")
			if err := compete(); !errors.Is(err, flock.ErrTimeout) {
				t.Fatalf("competing download: %v", err)
			}
			assertContents(stage, "sample.bin", "abc")
			contended = true
		},
	}
	if _, err := downloadEpisode(t.Context(), client, "long", destination, stage, manifest(payload)); err != nil {
		t.Fatal(err)
	}
	if !contended {
		t.Fatal("second transfer never attempted")
	}
	if err := compete(); err == nil || !strings.Contains(err.Error(), "destination already exists") {
		t.Fatalf("destination not rechecked after lock release: %v", err)
	}
	assertContents(destination, "sample.bin", payload)
	assertContents(destination, "manifest.json", string(manifest(payload)))
}
