//go:build !windows

package commands

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/muesli/cancelreader"
	"golang.org/x/term"
)

// notifyTerminalResize delivers a value on ch whenever the controlling
// terminal is resized (SIGWINCH). It returns a stop func that detaches the
// handler.
func notifyTerminalResize(ch chan<- os.Signal) (stop func()) {
	signal.Notify(ch, syscall.SIGWINCH)
	return func() { signal.Stop(ch) }
}

// Linux epoll cannot watch a regular file or /dev/null. For these sources
// cancelreader's plain-reader mode stops subsequent reads without owning stdin.
func attachReader(in *os.File) (cancelreader.CancelReader, error) {
	info, err := in.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 && !term.IsTerminal(int(in.Fd())) {
		return cancelreader.NewReader(struct{ io.Reader }{in})
	}
	return cancelreader.NewReader(in)
}
