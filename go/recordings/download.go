package recordings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

var (
	// ErrIncompleteDownload means a stream ended before the declared size.
	// A staged prefix can be retained and verified on a subsequent attempt.
	ErrIncompleteDownload = errors.New("download ended before the complete file arrived")
	// ErrChecksumMismatch means the complete file differs from the manifest.
	ErrChecksumMismatch = errors.New("download checksum mismatch")
	// ErrStagedFileTooLarge means the existing file cannot be resumed.
	ErrStagedFileTooLarge = errors.New("staged file exceeds the manifest size")
)

// Download verifies length, chunk order and SHA-256. Discard any partial
// output if an error is returned.
func Download(ctx context.Context, client pb.DataServiceClient, episode string, file File, limit int64, target io.Writer) error {
	_, err := download(ctx, client, episode, file, limit, target, nil, 0)
	return err
}

// ResumeDownload appends missing bytes to a caller-owned staged file and
// verifies the complete contents, including the existing prefix. It returns
// the total number of staged bytes, including on a stream interruption.
// The caller must have exclusive access to the file and is responsible for
// syncing and closing it. Start over on ErrStagedFileTooLarge or
// ErrChecksumMismatch. Only publish the completed file on success.
func ResumeDownload(ctx context.Context, client pb.DataServiceClient, episode string, file File, limit int64, target io.ReadWriteSeeker) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	offset, err := target.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if file.Size >= 0 && file.Size <= limit && offset > file.Size {
		return offset, ErrStagedFileTooLarge
	}
	if _, err := target.Seek(0, io.SeekStart); err != nil {
		return offset, err
	}
	return download(ctx, client, episode, file, limit, target, target, offset)
}

// A staged prefix can span gigabytes. Check cancellation between reads
// before opening the RPC so a cancelled resume does not hash the whole file.
type prefixReader struct {
	ctx    context.Context
	source io.Reader
}

func (r prefixReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(p)
}

func download(ctx context.Context, client pb.DataServiceClient, episode string, file File, limit int64, target io.Writer, prefix io.Reader, offset int64) (int64, error) {
	if file.Size < 0 || file.Size > limit || offset < 0 || offset > file.Size ||
		file.Path == "" || file.Path == ".." || file.Path == "." || path.Clean(file.Path) != file.Path ||
		strings.HasPrefix(file.Path, "/") || strings.HasPrefix(file.Path, "../") {
		return offset, errors.New("invalid episode file metadata")
	}
	if len(file.SHA256) != hex.EncodedLen(sha256.Size) {
		return offset, errors.New("file has no valid checksum")
	}
	want, err := hex.DecodeString(file.SHA256)
	if err != nil {
		return offset, errors.New("file has no valid checksum")
	}
	digest := sha256.New()
	if offset > 0 {
		// Reading the prefix also positions the shared reader/writer at the
		// requested offset. A short local read must not start a remote transfer.
		if _, err := io.CopyN(digest, prefixReader{ctx, prefix}, offset); err != nil {
			return offset, err
		}
	}
	if err := ctx.Err(); err != nil {
		return offset, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := client.Download(ctx, &pb.DataDownloadRequest{Episode: episode, Path: file.Path, Offset: offset})
	if err != nil {
		return offset, err
	}
	writer := io.MultiWriter(target, digest)
	for {
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		chunk, err := s.Recv()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return offset, ctxErr
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return offset, err
		}
		// The metadata on the final marker is part of the same contract. Check
		// the remaining length by subtraction to avoid overflowing an offset.
		if chunk.GetPath() != file.Path || chunk.GetOffset() != offset ||
			chunk.GetSize() != file.Size || chunk.GetSha256() != file.SHA256 ||
			int64(len(chunk.GetData())) > file.Size-offset {
			return offset, errors.New("download metadata or offsets do not match the manifest")
		}
		if len(chunk.GetData()) == 0 && !chunk.GetEof() {
			return offset, errors.New("empty non-final download chunk")
		}
		if len(chunk.GetData()) > 0 {
			n, err := writer.Write(chunk.GetData())
			offset += int64(n)
			if err != nil {
				return offset, err
			}
		}
		if chunk.GetEof() {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return offset, err
	}
	if offset != file.Size {
		return offset, ErrIncompleteDownload
	}
	if got := digest.Sum(nil); !bytes.Equal(got, want) {
		if prefix != nil {
			return offset, fmt.Errorf("%w for %s: got %x, manifest declares %s", ErrChecksumMismatch, file.Path, got, file.SHA256)
		}
		return offset, ErrChecksumMismatch
	}
	return offset, nil
}
