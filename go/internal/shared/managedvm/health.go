package managedvm

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// ConsoleTail returns the last few console lines, to append to a boot
// failure. Best-effort: a missing log just means there is nothing to add.
func ConsoleTail(name string) string {
	store, err := vm.NewStore()
	if err != nil {
		return ""
	}
	data, err := readFileTail(store.LogPath(name), consoleTailBytes)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > consoleTailLines {
		lines = lines[len(lines)-consoleTailLines:]
	}
	for i, l := range lines {
		lines[i] = SanitizeConsoleLine(l)
	}
	return fmt.Sprintf("\nlast console output (%s):\n  %s",
		store.LogPath(name), strings.Join(lines, "\n  "))
}

// readFileTail returns at most n bytes from the end of path.
func readFileTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > n {
		if _, err := f.Seek(-n, io.SeekEnd); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(io.LimitReader(f, n))
}

// SanitizeConsoleLine strips control characters before guest output reaches the
// terminal. The console is whatever the guest chose to print, and an escape
// sequence in it would otherwise be executed by the user's terminal rather than
// shown -- repositioning the cursor or rewriting what is already on screen.
func SanitizeConsoleLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		// C0 and C1 both: 0x9b and 0x9d are the 8-bit CSI and OSC introducers,
		// so stripping only the 7-bit ESC form leaves the same door open.
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return -1
		}
		return r
	}, s)
}

// consoleTailBytes bounds the read. A console log grows for the life of the VM,
// and only the last few lines are ever shown.
const consoleTailBytes = 8 << 10

const consoleTailLines = 15

// StillRunning reports whether name is up. A store it cannot read
// answers true: an unreadable store is no evidence the VM died, and giving up
// on it would abort a boot that is going fine.
func StillRunning(name string) bool {
	store, err := vm.NewStore()
	if err != nil {
		return true
	}
	st, err := store.Status(name)
	if err != nil {
		return true
	}
	// Only a VM the store knows about can be known to have died. No record at
	// all is inconclusive, not evidence of death.
	return !st.Exists || st.Running
}
