package recordings_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/recordings"
	"google.golang.org/grpc"
)

type fileStream struct {
	grpc.ServerStreamingClient[pb.DataDownloadChunk]
	replies []*pb.DataDownloadChunk
}

func (s *fileStream) Recv() (*pb.DataDownloadChunk, error) {
	if len(s.replies) == 0 {
		return nil, io.EOF
	}
	chunk := s.replies[0]
	s.replies = s.replies[1:]
	return chunk, nil
}

type stagedClient struct {
	pb.DataServiceClient
	ctx     context.Context
	request *pb.DataDownloadRequest
	replies []*pb.DataDownloadChunk
}

func (c *stagedClient) Download(ctx context.Context, r *pb.DataDownloadRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[pb.DataDownloadChunk], error) {
	c.ctx, c.request = ctx, r
	return &fileStream{replies: c.replies}, nil
}

func stagedFile(t *testing.T, content string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stage-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err = f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestResumeDownloadUsesFullFileLengthAndDigest(t *testing.T) {
	meta := recordings.File{Path: "clip", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	for _, tc := range []struct {
		name, prefix, suffix string
		want                 error
	}{
		{"resume", "a", "bc", nil},
		{"complete", "abc", "", nil},
		{"short", "a", "b", recordings.ErrIncompleteDownload},
		{"corrupt prefix", "x", "bc", recordings.ErrChecksumMismatch},
		{"corrupt suffix", "ab", "x", recordings.ErrChecksumMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stagedFile(t, tc.prefix)
			c := &stagedClient{}
			offset := int64(len(tc.prefix))
			// A completed transport can end without a distinct Eof marker.
			if tc.suffix != "" {
				c.replies = []*pb.DataDownloadChunk{{Path: meta.Path, Offset: offset, Data: []byte(tc.suffix), Size: meta.Size, Sha256: meta.SHA256}}
			}
			count, err := recordings.ResumeDownload(t.Context(), c, "episode", meta, meta.Size, f)
			if !errors.Is(err, tc.want) || count != int64(len(tc.prefix+tc.suffix)) {
				t.Fatalf("got %d bytes, %v", count, err)
			}
			if c.request == nil || c.request.Offset != offset || c.request.Episode != "episode" || c.request.Path != meta.Path || c.ctx.Err() != context.Canceled {
				t.Fatalf("request or stream lifetime: %v", c.request)
			}
			if got, err := os.ReadFile(f.Name()); err != nil || string(got) != tc.prefix+tc.suffix {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestResumeDownloadValidatesBeforeRPC(t *testing.T) {
	meta := recordings.File{Path: "clip", Size: 1, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("a")))}
	f := stagedFile(t, "ab")
	c := new(stagedClient)
	if n, err := recordings.ResumeDownload(t.Context(), c, "episode", meta, 1, f); !errors.Is(err, recordings.ErrStagedFileTooLarge) || n != 2 {
		t.Fatalf("oversize: %d, %v", n, err)
	}
	meta.Size = 2
	if _, err := recordings.ResumeDownload(t.Context(), c, "episode", meta, 1, f); err == nil {
		t.Fatal("accepted a file above the caller limit")
	}
	meta.SHA256 = "bad"
	if _, err := recordings.ResumeDownload(t.Context(), c, "episode", meta, 2, f); err == nil {
		t.Fatal("accepted an invalid digest")
	}
	if c.request != nil {
		t.Fatal("opened a stream for an invalid request")
	}
}

func TestDownloadRejectsBadTerminalMetadataAndOverrun(t *testing.T) {
	meta := recordings.File{Path: "clip", Size: 1, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("a")))}
	for _, tc := range []struct {
		name string
		last *pb.DataDownloadChunk
	}{
		{"terminal checksum", &pb.DataDownloadChunk{Path: meta.Path, Offset: 1, Size: 1, Sha256: "wrong", Eof: true}},
		{"terminal size", &pb.DataDownloadChunk{Path: meta.Path, Offset: 1, Size: 2, Sha256: meta.SHA256, Eof: true}},
		{"overrun", &pb.DataDownloadChunk{Path: meta.Path, Offset: 1, Size: 1, Sha256: meta.SHA256, Data: []byte("b"), Eof: true}},
		{"no progress", &pb.DataDownloadChunk{Path: meta.Path, Offset: 1, Size: 1, Sha256: meta.SHA256}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &stagedClient{replies: []*pb.DataDownloadChunk{{Path: meta.Path, Size: 1, Sha256: meta.SHA256, Data: []byte("a")}, tc.last}}
			var out bytes.Buffer
			if err := recordings.Download(t.Context(), c, "episode", meta, 1, &out); err == nil || out.String() != "a" || c.ctx.Err() != context.Canceled {
				t.Fatalf("got %q, %v", out.String(), err)
			}
		})
	}
}

type cancelOnRead struct {
	io.ReadWriteSeeker
	cancel context.CancelFunc
}

func (f cancelOnRead) Read(buf []byte) (int, error) {
	n, err := f.ReadWriteSeeker.Read(buf)
	f.cancel()
	return n, err
}

func TestResumeDownloadCancellationWhileCheckingPrefix(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	meta := recordings.File{Path: "clip", Size: 3, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))}
	file := cancelOnRead{stagedFile(t, "ab"), cancel}
	c := new(stagedClient)
	if n, err := recordings.ResumeDownload(ctx, c, "episode", meta, 3, file); n != 2 || !errors.Is(err, context.Canceled) || c.request != nil {
		t.Fatalf("cancelled prefix read returned %d, %v and request %v", n, err, c.request)
	}
}
