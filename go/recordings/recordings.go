// Package recordings reads episode indexes and verifies downloads and ZIP
// exports on a caller-owned device connection.
package recordings

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/status"
)

const ManifestLimit = 16 << 20

// File is the expected file metadata from the recording manifest.
type File = data.File

// Large libraries can contain megabytes of names and repeated metadata. Ask
// gRPC to compress the response, while retaining compatibility with agents
// that predate compression support. Only callers that filter by media should
// request the additional file metadata. This is a read-only, idempotent request.
func Index(ctx context.Context, client pb.DataServiceClient, includeMedia bool) (*pb.DataEpisodesResponse, error) {
	list, err := client.Episodes(ctx, &pb.DataEpisodesRequest{IncludeMedia: includeMedia}, grpc.MaxCallRecvMsgSize(64<<20), grpc.UseCompressor(gzip.Name))
	if status.Code(err) == codes.Unimplemented {
		return client.Episodes(ctx, &pb.DataEpisodesRequest{IncludeMedia: includeMedia}, grpc.MaxCallRecvMsgSize(64<<20))
	}
	return list, err
}

const DetailBatchLimit = 64

func ValidateBatch(ids []string) error {
	if len(ids) == 0 || len(ids) > DetailBatchLimit {
		return fmt.Errorf("choose between 1 and %d recordings", DetailBatchLimit)
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return errors.New("recording IDs must be nonempty and unique")
		}
		seen[id] = true
	}
	return nil
}

// Download verifies length, chunk order and SHA-256. Discard any partial
// output if an error is returned.
func Download(ctx context.Context, client pb.DataServiceClient, episode string, file File, limit int64, target io.Writer) error {
	if file.Size < 0 || file.Size > limit || file.Path == "" || file.Path == ".." || file.Path == "." || path.Clean(file.Path) != file.Path || strings.HasPrefix(file.Path, "/") || strings.HasPrefix(file.Path, "../") {
		return errors.New("invalid episode file metadata")
	}
	want, err := hex.DecodeString(file.SHA256)
	if err != nil || len(want) != sha256.Size {
		return errors.New("file has no valid checksum")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s, err := client.Download(ctx, &pb.DataDownloadRequest{Episode: episode, Path: file.Path})
	if err != nil {
		return err
	}
	digest := sha256.New()
	writer := io.MultiWriter(target, digest)
	var received int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if chunk.GetPath() != file.Path || chunk.GetOffset() != received || chunk.GetSize() != file.Size || chunk.GetSha256() != file.SHA256 || int64(len(chunk.GetData())) > file.Size-received {
			return errors.New("download metadata or offsets do not match the manifest")
		}
		n, err := writer.Write(chunk.GetData())
		if err != nil {
			return err
		}
		received += int64(n)
		if chunk.GetEof() {
			break
		}
	}
	if received != file.Size {
		return errors.New("download ended before the complete file arrived")
	}
	if !bytes.Equal(digest.Sum(nil), want) {
		return errors.New("download checksum mismatch")
	}
	return nil
}

// ExportBatch removes previous files if any export fails. The caller owns
// the returned temporary files on success.
func ExportBatch(ctx context.Context, client pb.DataServiceClient, episodes []string) ([]string, error) {
	var paths []string
	for _, episode := range episodes {
		filename, err := Export(ctx, client, episode)
		if err != nil {
			for _, file := range paths {
				_ = os.Remove(file)
			}
			return nil, fmt.Errorf("export %s: %w", episode, err)
		}
		paths = append(paths, filename)
	}
	return paths, nil
}

// exportVideoAdvice is the line of OPEN_RECORDING.txt about camera files. An
// episode whose cameras stored only their own frames or stills has no clip to
// point at.
func exportVideoAdvice(files []data.File) string {
	const openTheClip = "Video: open cameras/*/playable.mp4."
	cameraFiles := false
	for _, file := range files {
		if !strings.HasPrefix(file.Path, "cameras/") {
			continue
		}
		if file.Role == data.FileRoleDerived && path.Base(file.Path) == "playable.mp4" {
			return openTheClip
		}
		cameraFiles = true
	}
	if !cameraFiles {
		return openTheClip
	}
	return "Video: no camera of this episode has a playable.mp4. cameras/*/index.jsonl lists each stored frame or still with its file, byte offset, and capture time; .jpg stills open in an image viewer."
}

// Export saves a finalized episode to a verified ZIP in the temporary directory.
// The caller must remove the file when finished.
func Export(ctx context.Context, client pb.DataServiceClient, episode string) (filename string, err error) {
	r, err := client.Inspect(ctx, &pb.DataInspectRequest{Episode: episode})
	if err != nil {
		return "", err
	}
	var m data.Manifest
	if len(r.GetManifestJson()) > ManifestLimit {
		return "", errors.New("manifest exceeds export metadata limit")
	}
	if err = json.Unmarshal(r.GetManifestJson(), &m); err != nil {
		return "", err
	}
	if m.ID != episode || (m.State != "complete" && m.State != "interrupted") {
		return "", errors.New("stop recording before exporting this episode")
	}
	seen := map[string]bool{"manifest.json": true, "OPEN_RECORDING.txt": true}
	for _, f := range m.Files {
		if f.Path == "." || f.Path == ".." || f.Path == "" || path.Clean(f.Path) != f.Path || strings.HasPrefix(f.Path, "/") || strings.HasPrefix(f.Path, "../") || strings.ContainsAny(f.Path, "\\:\x00") || seen[f.Path] {
			return "", fmt.Errorf("invalid or duplicate export path %q", f.Path)
		}
		seen[f.Path] = true
	}
	f, err := os.CreateTemp("", "wendy-episode-*.zip")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = f.Close()
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	z := zip.NewWriter(f)
	w, err := z.Create("manifest.json")
	if err != nil {
		return "", err
	}
	if _, err = w.Write(r.GetManifestJson()); err != nil {
		return "", err
	}
	w, err = z.Create("OPEN_RECORDING.txt")
	if err != nil {
		return "", err
	}
	_, err = w.Write([]byte("Wendy Data episode export\n\nAll files are original, verified against manifest.json SHA-256 checksums.\nExtract this ZIP before opening files.\n\nROS 2: open .mcap files in an MCAP-compatible viewer, or use ros2 bag info/play on a bag directory containing metadata.yaml. SQLite .db3 bags retain their metadata and original message definitions/type names.\nAudio: open .wav segments in an audio editor. audio/*/index.jsonl records segment offsets and clock uncertainty.\n" + exportVideoAdvice(m.Files) + "\nTelemetry and events: JSONL, with episode-relative timestamps.\n\nROS bag receipt timestamps and sensor message header timestamps are distinct. ros2/*-clock_samples.jsonl preserves the measured mapping to the episode timeline. Original data is not downsampled by the viewer.\n"))
	if err != nil {
		return "", err
	}
	for _, item := range m.Files {
		w, err = z.CreateHeader(&zip.FileHeader{Name: item.Path, Method: zip.Store})
		if err != nil {
			return "", err
		}
		if err = Download(ctx, client, episode, item, item.Size, w); err != nil {
			return "", fmt.Errorf("%s: %w", item.Path, err)
		}
	}
	if err = z.Close(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	return f.Name(), nil
}
