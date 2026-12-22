// Package ros2 consumes ROS 2 streams on an existing Wendy agent connection.
package ros2

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
)

// BagStream is the minimal interface consumed by DownloadBag,
// satisfied by the gRPC grpc.ServerStreamingClient[agentpbv2.ROS2BagChunk]
// returned by client.DownloadBag.
type BagStream interface {
	Recv() (*agentpbv2.ROS2BagChunk, error)
}

// chunkResult carries the result of a single stream.Recv call.
type chunkResult struct {
	chunk *agentpbv2.ROS2BagChunk
	err   error
}

// DownloadBag pumps chunks from stream into a pipe, extracts the
// resulting tar archive to a temporary directory inside dest, then atomically
// renames it into place. If extraction fails the pump goroutine is unblocked
// via pr.CloseWithError and the context cancellation, and the temporary
// directory is removed. The caller must cancel the stream context on return
// to interrupt any blocked Recv.
func DownloadBag(ctx context.Context, stream BagStream, dest string) error {
	// Use a child context so we can signal the pump goroutine on extract error.
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pr, pw := io.Pipe()

	go func() {
		for {
			// Run Recv in its own goroutine so we can also select on dlCtx.Done,
			// allowing the extract-error path to unblock a streaming Recv call that
			// may not itself inspect the parent context (e.g. in tests or when the
			// underlying transport is slow to react to cancellation).
			recv := make(chan chunkResult, 1)
			go func() {
				chunk, err := stream.Recv()
				recv <- chunkResult{chunk, err}
			}()

			select {
			case <-dlCtx.Done():
				pw.CloseWithError(dlCtx.Err())
				return
			case r := <-recv:
				if r.err == io.EOF {
					pw.Close()
					return
				}
				if r.err != nil {
					pw.CloseWithError(r.err)
					return
				}
				if _, werr := pw.Write(r.chunk.GetData()); werr != nil {
					pw.CloseWithError(werr)
					return
				}
			}
		}
	}()

	// Extract to a temp directory inside dest so os.Rename is on the same FS.
	tmpDir, err := os.MkdirTemp(dest, ".bag-download-*")
	if err != nil {
		pr.CloseWithError(err)
		cancel()
		return err
	}

	if err := extractROS2BagArchive(pr, tmpDir); err != nil {
		// Unblock the pump goroutine and clean up the partial temp dir.
		pr.CloseWithError(err)
		cancel()
		_ = os.RemoveAll(tmpDir)
		return err
	}

	// Find the single top-level entry (bag directory) written by the extract.
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return fmt.Errorf("reading temp extract dir: %w", err)
	}
	if len(entries) != 1 {
		_ = os.RemoveAll(tmpDir)
		return fmt.Errorf("bag archive must contain exactly one top-level directory, got %d entries", len(entries))
	}
	bagName := entries[0].Name()
	finalPath := filepath.Join(dest, bagName)

	// Atomic rename: tmpDir/bagName → dest/bagName.
	if err := os.Rename(filepath.Join(tmpDir, bagName), finalPath); err != nil {
		_ = os.RemoveAll(tmpDir)
		return fmt.Errorf("renaming bag into place: %w", err)
	}
	_ = os.Remove(tmpDir) // remove now-empty temp wrapper dir; ignore error
	return nil
}

// extractROS2BagArchive unpacks the tar stream produced by DownloadBag into
// dest, rejecting entries that would escape it (SOC2-CC6, NIST-SI-10).
func extractROS2BagArchive(r io.Reader, dest string) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading bag archive: %w", err)
		}
		name := filepath.Clean(hdr.Name)
		if name == "" || filepath.IsAbs(name) || strings.HasPrefix(name, "..") {
			return fmt.Errorf("bag archive contains unsafe path %q", hdr.Name)
		}
		path := filepath.Join(dest, name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(path, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				if closeErr := f.Close(); closeErr != nil {
					return errors.Join(err, closeErr)
				}
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			// Skip symlinks and special files; bags only contain regular files.
		}
	}
}
