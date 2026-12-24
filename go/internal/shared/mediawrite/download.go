package mediawrite

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// DownloadMap fetches a (small) .bmap XML file to dst. The bmap is tiny, so a
// single GET with a short timeout is sufficient. Any failure is the caller's
// cue to fall back to dd. The download is atomic: data is written to a
// temporary file and renamed into place only on success, so an interrupted
// download never leaves a corrupt file for a later run to parse.
func DownloadMap(ctx context.Context, url, dst string) error {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetching bmap: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bmap returned status %d", resp.StatusCode)
	}

	f, err := os.CreateTemp(filepath.Dir(dst), ".bmap-*")
	if err != nil {
		return fmt.Errorf("creating bmap file: %w", err)
	}
	tmp := f.Name()
	n, err := io.Copy(f, io.LimitReader(resp.Body, (64<<20)+1))
	if n > 64<<20 {
		err = fmt.Errorf("block map exceeds size limit")
	}
	if err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("writing bmap file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("closing bmap file: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("finalizing bmap file: %w", err)
	}
	return nil
}
