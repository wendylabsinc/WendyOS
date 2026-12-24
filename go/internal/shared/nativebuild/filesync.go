package nativebuild

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

type fileSyncEntry = projectinput.SyncEntry

// ChunkSize is the largest content payload sent in one file-sync message.
const ChunkSize = 4 * 1024 * 1024

// buildLocalManifest walks root (a directory) and returns a FileSyncEntry for
// every regular file found: path relative to root, size, SHA256 bytes, and
// Unix permission bits as uint32. Symlinks and non-regular files are skipped.
func buildLocalManifest(ctx context.Context, root string) ([]*agentpb.FileSyncEntry, error) {
	var entries []*agentpb.FileSyncEntry

	err := fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("stat %s: %w", path, err)
		}

		absPath := filepath.Join(root, path)
		h := sha256.New()
		f, err := os.Open(absPath)
		if err != nil {
			return fmt.Errorf("open %s: %w", absPath, err)
		}
		defer f.Close()

		if _, err := io.Copy(h, f); err != nil {
			return fmt.Errorf("hashing %s: %w", absPath, err)
		}

		entries = append(entries, &agentpb.FileSyncEntry{
			Path:   path,
			Size:   info.Size(),
			Sha256: append([]byte(nil), h.Sum(nil)...),
			Mode:   uint32(info.Mode().Perm()),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

type modeOnlyChange struct {
	path    string
	oldMode uint32
	newMode uint32
	entry   *agentpb.FileSyncEntry
}

type manifestDiff struct {
	contentTransfers []string
	modeOnly         []modeOnlyChange
	staleRemote      []string
}

// diffManifests compares the full file identity and classifies files into
// content transfers, mode-only changes, and stale remote files.
func diffManifests(local, remote *agentpb.FileSyncManifest) manifestDiff {
	remoteByPath := make(map[string]*agentpb.FileSyncEntry, len(remote.GetFiles()))
	for _, e := range remote.GetFiles() {
		remoteByPath[e.Path] = e
	}

	localPaths := make(map[string]struct{}, len(local.GetFiles()))
	var diff manifestDiff
	for _, e := range local.GetFiles() {
		localPaths[e.Path] = struct{}{}
		remoteEntry, ok := remoteByPath[e.Path]
		if !ok || remoteEntry == nil {
			diff.contentTransfers = append(diff.contentTransfers, e.Path)
			continue
		}

		sameContent := remoteEntry.Size == e.Size && bytes.Equal(remoteEntry.Sha256, e.Sha256)
		sameMode := remoteEntry.Mode == e.Mode
		switch {
		case !sameContent:
			diff.contentTransfers = append(diff.contentTransfers, e.Path)
		case !sameMode:
			diff.modeOnly = append(diff.modeOnly, modeOnlyChange{
				path:    e.Path,
				oldMode: remoteEntry.Mode,
				newMode: e.Mode,
				entry:   e,
			})
		}
	}

	for _, e := range remote.GetFiles() {
		if _, ok := localPaths[e.Path]; !ok {
			diff.staleRemote = append(diff.staleRemote, e.Path)
		}
	}

	sort.Strings(diff.contentTransfers)
	sort.Slice(diff.modeOnly, func(i, j int) bool {
		return diff.modeOnly[i].path < diff.modeOnly[j].path
	})
	sort.Strings(diff.staleRemote)
	return diff
}

// TransferProgress is a snapshot after sending one chunk.
type TransferProgress struct {
	Name                          string
	FileSent, FileSize, TotalSent int64
	Elapsed                       time.Duration
	Index, Count                  int
}

// Reporter sends optional progress events to the host. It does not write
// to a terminal or decide how the client should display byte counters.
type Reporter struct {
	Logf     func(format string, args ...any)
	Chunk    func(TransferProgress)
	FileDone func()
}

func (r Reporter) log(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// SyncFiles sends the changes in entries to the agent application directory.
func (r Reporter) SyncFiles(ctx context.Context, conn *grpcclient.AgentConnection, appID string, entries []projectinput.SyncEntry) error {
	manifest, files, err := buildCombinedManifest(ctx, entries)
	if err != nil {
		return fmt.Errorf("building local manifest: %w", err)
	}
	return r.sync(ctx, conn, appID, manifest, files)
}

func (r Reporter) sync(ctx context.Context, conn *grpcclient.AgentConnection, appID string, localManifest *agentpb.FileSyncManifest, localFiles map[string]string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if conn == nil || conn.FileSyncService == nil {
		return fmt.Errorf("target has no file sync service")
	}
	// End the stream even on a local file error or unexpected response.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Open bidi stream.
	stream, err := conn.FileSyncService.SyncFiles(ctx)
	if err != nil {
		return fmt.Errorf("opening SyncFiles stream: %w", err)
	}

	// Send FileSyncStart with the local manifest.
	if err := stream.Send(&agentpb.FileSyncRequest{
		RequestType: &agentpb.FileSyncRequest_Start{
			Start: &agentpb.FileSyncStart{
				AppId:    appID,
				Manifest: localManifest,
			},
		},
	}); err != nil {
		return fmt.Errorf("sending FileSyncStart: %w", err)
	}

	// Receive FileSyncManifest from agent.
	resp, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receiving agent manifest: %w", err)
	}
	agentManifestMsg, ok := resp.ResponseType.(*agentpb.FileSyncResponse_Manifest)
	if !ok {
		return fmt.Errorf("expected FileSyncManifest, got %T", resp.ResponseType)
	}

	// Compute diff.
	diff := diffManifests(localManifest, agentManifestMsg.Manifest)

	if len(diff.contentTransfers) == 0 && len(diff.modeOnly) == 0 && len(diff.staleRemote) == 0 {
		if err := stream.CloseSend(); err != nil {
			return fmt.Errorf("closing stream: %w", err)
		}
		resp, err := stream.Recv()
		if err != nil && err != io.EOF {
			return fmt.Errorf("receiving complete: %w", err)
		}
		if err == nil {
			if _, ok := resp.ResponseType.(*agentpb.FileSyncResponse_Complete); !ok {
				return fmt.Errorf("expected FileSyncComplete, got %T", resp.ResponseType)
			}
		}
		r.log("Files up to date.")
		return nil
	}

	// Compute total bytes to transfer for progress display.
	localByPath := make(map[string]*agentpb.FileSyncEntry, len(localManifest.GetFiles()))
	for _, e := range localManifest.GetFiles() {
		localByPath[e.Path] = e
	}
	var totalBytes int64
	for _, path := range diff.contentTransfers {
		if e, ok := localByPath[path]; ok {
			totalBytes += e.Size
		}
	}

	fileCount := len(diff.contentTransfers)
	fileIdx := 0
	var sentBytes int64
	transferStart := time.Now()

	if fileCount > 0 {
		r.log("Syncing files...")
	}

	// Transfer each file.
	for _, agentPath := range diff.contentTransfers {
		localPath, ok := localFiles[agentPath]
		if !ok {
			return fmt.Errorf("no local path for %q", agentPath)
		}

		entry, ok := localByPath[agentPath]
		if !ok {
			return fmt.Errorf("no manifest entry for %q", agentPath)
		}

		f, err := os.Open(localPath)
		if err != nil {
			return fmt.Errorf("opening %s: %w", localPath, err)
		}

		h := sha256.New()
		buf := make([]byte, ChunkSize)
		var fileSent int64
		var sequence uint64

		sendChunk := func(data []byte) error {
			if _, err := h.Write(data); err != nil {
				return err
			}
			fileSent += int64(len(data))
			sentBytes += int64(len(data))
			return stream.Send(&agentpb.FileSyncRequest{
				RequestType: &agentpb.FileSyncRequest_Chunk{
					Chunk: &agentpb.FileSyncChunk{
						Path:           agentPath,
						Data:           data,
						Sequence:       sequence,
						CumulativeSize: fileSent,
						Sha256:         h.Sum(nil),
					},
				},
			})
		}

		if entry.Size == 0 {
			if err := sendChunk(nil); err != nil {
				f.Close()
				return fmt.Errorf("sending empty chunk for %s: %w", agentPath, err)
			}
		} else {
			for {
				n, readErr := f.Read(buf)
				if n > 0 {
					if err := sendChunk(buf[:n]); err != nil {
						f.Close()
						return fmt.Errorf("sending chunk for %s: %w", agentPath, err)
					}
					if r.Chunk != nil {
						r.Chunk(TransferProgress{
							Name: agentPath, FileSent: fileSent, FileSize: entry.Size, TotalSent: sentBytes,
							Elapsed: time.Since(transferStart), Index: fileIdx + 1, Count: fileCount,
						})
					}
					sequence++
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					f.Close()
					return fmt.Errorf("reading %s: %w", localPath, readErr)
				}
			}
		}
		f.Close()

		streamingHash := h.Sum(nil)
		if fileSent != entry.Size {
			return fmt.Errorf("file %q changed during transfer (manifest size %d, streamed %d)",
				agentPath, entry.Size, fileSent)
		}
		if !bytes.Equal(streamingHash, entry.Sha256) {
			return fmt.Errorf("file %q changed during transfer", agentPath)
		}

		if err := stream.Send(&agentpb.FileSyncRequest{
			RequestType: &agentpb.FileSyncRequest_Commit{
				Commit: &agentpb.FileSyncCommit{
					Path:   agentPath,
					Sha256: entry.Sha256,
					Size:   entry.Size,
				},
			},
		}); err != nil {
			return fmt.Errorf("sending commit for %s: %w", agentPath, err)
		}

		resp, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("receiving ack for %s: %w", agentPath, err)
		}
		ack, ok := resp.ResponseType.(*agentpb.FileSyncResponse_Ack)
		if !ok {
			return fmt.Errorf("expected FileSyncAck for %s, got %T", agentPath, resp.ResponseType)
		}
		if ack.Ack.Path != agentPath {
			return fmt.Errorf("ack path mismatch: expected %q, got %q", agentPath, ack.Ack.Path)
		}

		fileIdx++
		if r.FileDone != nil && entry.Size > 0 {
			r.FileDone()
		}
	}

	for _, change := range diff.modeOnly {
		r.log("mode changed: %s %04o -> %04o", change.path, change.oldMode, change.newMode)
		if err := stream.Send(&agentpb.FileSyncRequest{
			RequestType: &agentpb.FileSyncRequest_Chmod{
				Chmod: &agentpb.FileSyncChmod{
					Path:   change.path,
					Mode:   change.entry.Mode,
					Size:   change.entry.Size,
					Sha256: change.entry.Sha256,
				},
			},
		}); err != nil {
			return fmt.Errorf("sending mode update for %s: %w", change.path, err)
		}

		resp, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("receiving ack for %s: %w", change.path, err)
		}
		ack, ok := resp.ResponseType.(*agentpb.FileSyncResponse_Ack)
		if !ok {
			return fmt.Errorf("expected FileSyncAck for %s, got %T", change.path, resp.ResponseType)
		}
		if ack.Ack.Path != change.path {
			return fmt.Errorf("ack path mismatch: expected %q, got %q", change.path, ack.Ack.Path)
		}
	}

	if len(diff.staleRemote) > 0 {
		for _, path := range diff.staleRemote {
			r.log("deleted: %s", path)
		}
		if err := stream.Send(&agentpb.FileSyncRequest{
			RequestType: &agentpb.FileSyncRequest_Delete{
				Delete: &agentpb.FileSyncDelete{Paths: append([]string(nil), diff.staleRemote...)},
			},
		}); err != nil {
			return fmt.Errorf("sending delete request: %w", err)
		}
	}

	if err := stream.CloseSend(); err != nil {
		return fmt.Errorf("closing stream: %w", err)
	}

	resp, err = stream.Recv()
	if err != nil && err != io.EOF {
		return fmt.Errorf("receiving complete: %w", err)
	}
	if err == nil {
		if _, ok := resp.ResponseType.(*agentpb.FileSyncResponse_Complete); !ok {
			return fmt.Errorf("expected FileSyncComplete, got %T", resp.ResponseType)
		}
	}

	if fileCount > 0 {
		r.log("Total: %s in %d file(s)", humanize.Bytes(uint64(totalBytes)), fileCount)
	}
	return nil
}

// buildCombinedManifest assembles the local manifest from all fileSyncEntry values
// and returns:
//   - the combined FileSyncManifest for the FileSyncStart message
//   - a map from agent-relative path → absolute local path (for chunk transfer)
func buildCombinedManifest(ctx context.Context, entries []fileSyncEntry) (*agentpb.FileSyncManifest, map[string]string, error) {
	var files []*agentpb.FileSyncEntry
	localFiles := make(map[string]string)

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		info, err := os.Stat(e.LocalPath)
		if err != nil {
			return nil, nil, fmt.Errorf("stat %s: %w", e.LocalPath, err)
		}

		if !info.IsDir() {
			// Single file: compute the entry directly.
			agentPath := e.RemotePath
			h := sha256.New()
			f, err := os.Open(e.LocalPath)
			if err != nil {
				return nil, nil, fmt.Errorf("open %s: %w", e.LocalPath, err)
			}
			if _, err := io.Copy(h, f); err != nil {
				f.Close()
				return nil, nil, fmt.Errorf("hashing %s: %w", e.LocalPath, err)
			}
			f.Close()

			files = append(files, &agentpb.FileSyncEntry{
				Path:   agentPath,
				Size:   info.Size(),
				Sha256: append([]byte(nil), h.Sum(nil)...),
				Mode:   uint32(info.Mode().Perm()),
			})
			localFiles[agentPath] = e.LocalPath
		} else {
			// Directory: walk and prefix paths.
			subEntries, err := buildLocalManifest(ctx, e.LocalPath)
			if err != nil {
				return nil, nil, fmt.Errorf("building manifest for %s: %w", e.LocalPath, err)
			}
			for _, se := range subEntries {
				relPath := se.Path
				var agentPath string
				if e.RemotePath != "" {
					agentPath = e.RemotePath + "/" + relPath
				} else {
					agentPath = relPath
				}
				se.Path = agentPath
				files = append(files, se)
				localFiles[agentPath] = filepath.Join(e.LocalPath, relPath)
			}
		}
	}

	return &agentpb.FileSyncManifest{Files: files}, localFiles, nil
}
