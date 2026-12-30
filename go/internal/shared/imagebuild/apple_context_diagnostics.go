package imagebuild

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/buildprogress"
)

const (
	// Apple Container reports an empty context transfer as 2B. Keep the threshold
	// deliberately tiny to avoid diagnosing legitimate, heavily-.dockerignored
	// projects as the /tmp builder regression.
	appleContainerSuspiciousContextBytes = 2
	appleContainerContextFileScanLimit   = 128
	appleContainerContextLineLimit       = 64 << 10
)

var errAppleContainerContextScanDone = errors.New("apple-container context scan done")

type AppleContainerContextStats struct {
	FileCount int
	truncated bool
}

type AppleContainerBuildContextMonitor struct {
	ContextPath string
	PathInTmp   bool
	Stats       AppleContainerContextStats

	line               []byte
	sawContextTransfer bool
	contextBytes       int64
}

func newAppleContainerBuildContextMonitor(contextPath string) *AppleContainerBuildContextMonitor {
	return &AppleContainerBuildContextMonitor{
		ContextPath: contextPath,
		PathInTmp:   appleContainerPathInTmp(contextPath),
		Stats:       scanAppleContainerBuildContext(contextPath),
	}
}

func (m *AppleContainerBuildContextMonitor) wrapStream(w io.Writer) io.Writer {
	if m == nil {
		return w
	}
	return io.MultiWriter(w, m)
}

func (m *AppleContainerBuildContextMonitor) Write(p []byte) (int, error) {
	m.line = append(m.line, p...)
	for {
		i := bytes.IndexByte(m.line, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(m.line[:i]), "\r")
		m.line = m.line[i+1:]
		m.observeLine(line)
	}
	if len(m.line) > appleContainerContextLineLimit {
		m.line = m.line[:0]
	}
	return len(p), nil
}

func (m *AppleContainerBuildContextMonitor) observeLine(line string) {
	bytes, ok := buildprogress.ParseBuildContextTransferBytes(line)
	if !ok {
		return
	}
	m.sawContextTransfer = true
	m.contextBytes = bytes
}

func (m *AppleContainerBuildContextMonitor) wrapBuildError(err error) error {
	if err == nil || m == nil {
		return err
	}
	if diagnosis := m.Diagnosis(); diagnosis != "" {
		return fmt.Errorf("%s: %w", diagnosis, err)
	}
	return err
}

func (m *AppleContainerBuildContextMonitor) Diagnosis() string {
	if m == nil || !m.PathInTmp || m.Stats.FileCount == 0 || !m.sawContextTransfer || m.contextBytes > appleContainerSuspiciousContextBytes {
		return ""
	}
	files := fmt.Sprintf("%d files", m.Stats.FileCount)
	if m.Stats.FileCount == 1 {
		files = "1 file"
	}
	if m.Stats.truncated {
		files = "at least " + files
	}
	return fmt.Sprintf("Apple Container transferred an empty build context (%d B) even though %s contains %s. This matches a known apple-container issue with /tmp and /private/tmp paths; move the project to a non-/tmp directory and retry", m.contextBytes, m.ContextPath, files)
}

func scanAppleContainerBuildContext(contextPath string) AppleContainerContextStats {
	var stats AppleContainerContextStats
	if contextPath == "" {
		return stats
	}
	err := filepath.WalkDir(contextPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		stats.FileCount++
		if stats.FileCount >= appleContainerContextFileScanLimit {
			stats.truncated = true
			return errAppleContainerContextScanDone
		}
		return nil
	})
	if err != nil && !errors.Is(err, errAppleContainerContextScanDone) {
		return AppleContainerContextStats{}
	}
	return stats
}

func appleContainerPathInTmp(path string) bool {
	if isTmpPath(path) {
		return true
	}
	canonical, err := filepath.EvalSymlinks(path)
	return err == nil && isTmpPath(canonical)
}

func isTmpPath(path string) bool {
	clean := filepath.Clean(path)
	return clean == "/tmp" || strings.HasPrefix(clean, "/tmp/") || clean == "/private/tmp" || strings.HasPrefix(clean, "/private/tmp/")
}
