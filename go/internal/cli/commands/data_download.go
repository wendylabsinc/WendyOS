package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/recordings"
)

type downloadManifest struct {
	Files []struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	} `json:"files"`
}

// absDisplayPath is how a data command names a local path it wrote. The
// default download destination is the episode ID itself, so a relative path
// printed "Downloaded <id> to <id>" and never said where that was. The path is
// returned unchanged when the working directory cannot be read.
func absDisplayPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// dataDownloadResult is the --json payload of "wendy data download". Unlike
// every other data subcommand this one reports what it wrote to the local
// filesystem, which no wire message describes, so it is a command-shaped struct
// rather than a protocol buffer message. Paths are relative to destination and
// include the manifest the command writes itself; bytes is the total written.
type dataDownloadResult struct {
	Episode     string   `json:"episode"`
	Destination string   `json:"destination"`
	Files       []string `json:"files"`
	Bytes       int64    `json:"bytes"`
}

func checkDownloadDestination(destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("destination already exists: %s", absDisplayPath(destination))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Keep the lock outside the staging tree so it survives publication. Every
// resume must own the staged prefix from the first read through the rename.
func downloadEpisode(ctx context.Context, client agentpbv2.DataServiceClient, id, destination, stage string, manifest []byte) (*dataDownloadResult, error) {
	var mf downloadManifest
	if err := json.Unmarshal(manifest, &mf); err != nil {
		return nil, err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return nil, err
	}
	unlock, err := flock.Acquire(filepath.Join(parent, "."+filepath.Base(destination)+".lock"), 0)
	if errors.Is(err, flock.ErrTimeout) {
		return nil, fmt.Errorf("another download is using %s: %w", absDisplayPath(destination), err)
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := checkDownloadDestination(destination); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stage, 0o750); err != nil {
		return nil, err
	}
	result := &dataDownloadResult{Episode: id, Destination: destination}
	for _, meta := range mf.Files {
		if err := downloadOne(ctx, client, id, stage, meta.Path, meta.Size, meta.SHA256); err != nil {
			return nil, err
		}
		result.Files = append(result.Files, meta.Path)
		result.Bytes += meta.Size
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), manifest, 0o640); err != nil {
		return nil, err
	}
	result.Files = append(result.Files, "manifest.json")
	result.Bytes += int64(len(manifest))
	if err := os.Rename(stage, destination); err != nil {
		return nil, err
	}
	return result, nil
}

// stagedFilePath resolves a manifest-relative path inside the staging
// directory and rejects anything that would land outside it. Both sides are
// made absolute first: filepath.Join cleans its result, so a relative root such
// as "./ep2.partial" would otherwise never match a "./ep2.partial/" prefix and
// every file in the manifest would be refused.
func stagedFilePath(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || filepath.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
		return "", errors.New("server returned unsafe file path")
	}
	base, e := filepath.Abs(root)
	if e != nil {
		return "", e
	}
	p := filepath.Join(base, rel)
	if !strings.HasPrefix(p, base+string(os.PathSeparator)) {
		return "", errors.New("server file path escapes destination")
	}
	return p, nil
}

func downloadOne(ctx context.Context, c agentpbv2.DataServiceClient, id, root, rel string, size int64, wantHash string) (err error) {
	p, e := stagedFilePath(root, rel)
	if e != nil {
		return e
	}
	if e := os.MkdirAll(filepath.Dir(p), 0o750); e != nil {
		return e
	}
	f, e := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o640)
	if e != nil {
		return e
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	meta := recordings.File{Path: rel, Size: size, SHA256: wantHash}
	offset, e := recordings.ResumeDownload(ctx, c, id, meta, size, f)
	switch {
	case errors.Is(e, recordings.ErrStagedFileTooLarge):
		return discardStagedFile(f, p, fmt.Errorf("staged file for %s holds %d bytes but the manifest declares %d", rel, offset, size))
	case errors.Is(e, recordings.ErrChecksumMismatch):
		return discardStagedFile(f, p, e)
	case errors.Is(e, recordings.ErrIncompleteDownload):
		if err := f.Sync(); err != nil {
			return err
		}
		return fmt.Errorf("download of %s ended at %d of %d bytes; re-run to resume from the staged file %s", rel, offset, size, p)
	case e != nil:
		return fmt.Errorf("downloading %s: %w", rel, e)
	default:
		return f.Sync()
	}
}

// discardStagedFile truncates a staged file that cannot be resumed and returns
// an error naming both the cause and the staged path.
//
// Resume starts from the staged file's own size (see downloadOne), so a staged
// file that is already the full size with the wrong contents, or longer than
// the manifest declares, is not a transient failure: every later run reads the
// same size, asks for no bytes, and fails the same way. Truncating to zero is
// what makes the next run refetch the file. The path is named because the file
// lives under a ".partial" sibling of the destination that the user never asked
// for by name and would otherwise have to guess at.
func discardStagedFile(f *os.File, path string, cause error) error {
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("%w; the staged file %s could not be discarded (%v), so remove it by hand before retrying", cause, path, err)
	}
	return fmt.Errorf("%w; discarded the staged file %s, so a re-run refetches it", cause, path)
}
