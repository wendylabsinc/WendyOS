//go:build windows

package commands

import (
	"os"

	"github.com/muesli/cancelreader"
	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

// notifyTerminalResize is a no-op on Windows, which has no SIGWINCH-equivalent
// signal. The attach session still runs; it just won't propagate live terminal
// resizes to the remote PTY.
func notifyTerminalResize(ch chan<- os.Signal) (stop func()) {
	return func() {}
}

// cancelreader opens CONIN$ on Windows. For redirected stdin use our own
// handle so Close interrupts a blocked pipe read without closing os.Stdin.
func attachReader(in *os.File) (cancelreader.CancelReader, error) {
	if term.IsTerminal(int(in.Fd())) {
		return cancelreader.NewReader(in)
	}
	process := windows.CurrentProcess()
	var handle windows.Handle
	if err := windows.DuplicateHandle(process, windows.Handle(in.Fd()), process, &handle, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return nil, err
	}
	return &attachFileReader{os.NewFile(uintptr(handle), in.Name())}, nil
}

type attachFileReader struct{ *os.File }

func (f *attachFileReader) Cancel() bool { _ = f.Close(); return true }
