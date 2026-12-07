package sessionbroker

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/version"
	"google.golang.org/grpc/metadata"
)

// The CLI and the detached helper compare executable builds even when two
// development builds share a version string and IPC schema. Only a broker
// started from this CLI's own helper path is replaced: another installation,
// such as the desktop app's bundled CLI, shares the same settings directory.
// Mobile brokers live inside the installed app and tunnel extension, which the
// OS updates together.
const brokerBuildHeader = "wendy-session-broker-build"

func embeddedBuildID() string { return "embedded-" + version.Version }

// runningExecutablePath is the helper path a broker publishes with its build.
var runningExecutablePath = func() string {
	if embeddedHost.Load() != nil {
		return ""
	}
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return path
}

func runningBuildID() (string, error) {
	if embeddedHost.Load() != nil {
		return embeddedBuildID(), nil
	}
	return runningExecutableID()
}

var runningExecutableID = sync.OnceValues(func() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "linux" {
		// An installer can replace the path while the old image is running.
		path = "/proc/self/exe"
	}
	return executableBuildID(path)
})

var helperImage struct {
	sync.Mutex
	info os.FileInfo
	id   string
}

func expectedBuildID() (string, error) {
	if embeddedHost.Load() != nil {
		return embeddedBuildID(), nil
	}
	path, err := HelperExecutable()
	if err != nil {
		return "", err
	}
	return executableBuildID(path)
}

func executableBuildID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	helperImage.Lock()
	defer helperImage.Unlock()
	if prev := helperImage.info; prev != nil && os.SameFile(prev, info) && prev.Size() == info.Size() && prev.ModTime() == info.ModTime() {
		return helperImage.id, nil
	}

	// Go ELF executables carry a linker build ID, including stripped builds.
	// On PE and Mach-O, the linker puts a quoted ID at the start of text.
	// If no ID is available in the header, use the complete image.
	var src io.Reader = f
	if image, err := elf.NewFile(f); err == nil {
		if note := image.Section(".note.go.buildid"); note != nil && note.Size > 16 && note.Size < 4096 {
			src = note.Open()
		}
	} else {
		var prefix [32 * 1024]byte
		n, _ := f.ReadAt(prefix[:], 0)
		if _, rest, found := bytes.Cut(prefix[:n], []byte("\xff Go build ID: \"")); found {
			if id, _, end := bytes.Cut(rest, []byte("\"\n \xff")); end && len(id) > 0 {
				src = bytes.NewReader(id)
			}
		}
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, src); err != nil {
		return "", err
	}
	helperImage.id = hex.EncodeToString(digest.Sum(nil))
	helperImage.info = info
	return helperImage.id, nil
}

var errBrokerBuildUnknown = errors.New("could not identify the installed Wendy CLI")

type obsoleteBroker struct{ spec Spec }

func (*obsoleteBroker) Error() string {
	return "the running Wendy broker was started by a different CLI build"
}

func (s stateFile) checkBuild() error {
	expected, err := expectedBuildID()
	if err != nil {
		return fmt.Errorf("%w: %w", errBrokerBuildUnknown, err)
	}
	if s.BuildID == expected {
		return nil
	}
	if s.Executable != "" && embeddedHost.Load() == nil {
		// Replacing another installation's compatible broker would make the
		// two installations replace each other on every command.
		if path, err := HelperExecutable(); err == nil && filepath.Clean(path) != filepath.Clean(s.Executable) {
			return nil
		}
	}
	return &obsoleteBroker{s.Spec}
}

func (s stateFile) checkResponse(header metadata.MD) error {
	if ids := header.Get(brokerBuildHeader); len(ids) != 1 || ids[0] != s.BuildID {
		return &obsoleteBroker{s.Spec}
	}
	return nil
}
