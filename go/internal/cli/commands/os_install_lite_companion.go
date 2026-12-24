//go:build darwin || linux || windows

package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/litecompanion"
)

// Keep the verified image for the duration of this install, including retry.
type liteCompanionDownload struct {
	companion *firmwareCompanion
	url       string
	// data is the image of a local build (see buildLiteCompanion): it is
	// written to the file instead of downloaded from url.
	data []byte
	path string
}

func (d *liteCompanionDownload) file(ctx context.Context) (string, error) {
	if d.path == "" {
		var err error
		if d.data != nil {
			d.path, err = litecompanion.WriteImage(d.data)
		} else {
			d.path, err = downloadLiteCompanion(ctx, d.url, d.companion)
		}
		if err != nil {
			return "", err
		}
	}
	return d.path, nil
}

func (d *liteCompanionDownload) close() {
	if d.path != "" {
		os.Remove(d.path)
	}
}

func (d *liteCompanionDownload) image() litecompanion.Download {
	return litecompanion.Download{BuildID: d.companion.BuildID, File: d.file}
}

func installLiteCompanion(ctx context.Context, port discovery.SerialPortInfo, interactive bool, download *liteCompanionDownload) (discovery.SerialPortInfo, error) {
	defer download.close()
	return litecompanion.Install(ctx, port, func(port discovery.SerialPortInfo) (discovery.SerialPortInfo, error) {
		return waitInstalledLiteUSB(ctx, port, interactive, "companion update", "update")
	}, download.image(), func(format string, args ...any) { installNote(os.Stdout, format, args...) })
}

func downloadLiteCompanion(ctx context.Context, downloadURL string, companion *firmwareCompanion) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading companion firmware: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("companion download returned status %d", resp.StatusCode)
	}
	file, err := os.CreateTemp("", "wendy-companion-*.bin")
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(resp.Body, companion.SizeBytes+1))
	closeErr := file.Close()
	switch {
	case copyErr != nil:
		err = copyErr
	case closeErr != nil:
		err = closeErr
	case size != companion.SizeBytes:
		err = fmt.Errorf("companion download has size %d, expected %d", size, companion.SizeBytes)
	case !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), companion.Checksum):
		err = fmt.Errorf("companion firmware checksum mismatch")
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}
