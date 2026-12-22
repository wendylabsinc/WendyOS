//go:build darwin || linux || windows

// Package processoutput captures subprocess output with an optional one-line display.
package processoutput

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

const (
	maxStderrBytes = 512 << 10
	maxLineBytes   = 16 * 1024
)

// waitDelay is how long Run waits, after the build is stopped, for anything the
// build started to close its output.
var waitDelay = 2 * time.Second

// Capture writes both subprocess streams to a single log.
type Capture struct {
	mu            sync.Mutex
	console       io.Writer
	stderr        io.Writer
	log           *os.File
	logErr        error
	started       bool
	verbose       bool
	tty           *os.File
	painted       bool
	lineOpen      bool
	styleProgress func(string) string

	line       []byte
	truncated  bool
	lastWasCR  bool
	stderrBuf  stderrBuffer
	stderrOpen bool

	commandFailed bool
	failureShown  bool
	scanStart     int64 // Exclude diagnostics already shown before a retry.
}

// New streams verbose output to stdout and stderr separately. Otherwise
// it optionally styles the live terminal line on stdout with styleProgress.
func New(stdout, stderr io.Writer, log *os.File, verbose bool, styleProgress func(string) string) *Capture {
	c := &Capture{console: stdout, stderr: stderr, log: log, verbose: verbose, styleProgress: styleProgress}
	if file, ok := stdout.(*os.File); !verbose && ok && term.IsTerminal(int(file.Fd())) && os.Getenv("TERM") != "dumb" {
		c.tty = file
	}
	return c
}

// Run captures both streams and stops the build process tree on cancellation,
// then calls the Cancel that cmd already had, which can release what the tree
// does not hold, such as a container.
// cmd must be created with exec.CommandContext using ctx.
func (c *Capture) Run(ctx context.Context, cmd *exec.Cmd) error {
	release := cmd.Cancel
	configureCancellation(cmd)
	stopTree := cmd.Cancel
	cmd.Cancel = func() error {
		err := stopTree()
		_ = release()
		return err
	}
	cmd.WaitDelay = waitDelay
	c.stderrBuf.reset()
	c.failureShown = false
	cmd.Stdout, cmd.Stderr = c, stderrWriter{c}
	err := cmd.Run()
	c.commandFailed = err != nil
	c.finishLine()
	if err == nil {
		// A later failure must not replay a successful command's stderr.
		c.stderrBuf.reset()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// StartStep prints a heading and starts a fresh live row beneath it.
func (c *Capture) StartStep(heading string) {
	c.ClearProgress()
	if c.lineOpen {
		c.writeLog([]byte("\n"))
		if c.verbose {
			fmt.Fprintln(c.console)
		}
	}
	line := heading + "\n"
	c.writeLog([]byte(line))
	fmt.Fprint(c.console, line)
}

// Started reports whether anything was sent to the log, even if writing the
// log file failed.
func (c *Capture) Started() bool { return c.started }

func (c *Capture) writeLog(p []byte) {
	if len(p) > 0 {
		c.started = true
		c.lineOpen = p[len(p)-1] != '\n'
	}
	if c.logErr == nil {
		_, c.logErr = c.log.Write(p)
	}
}

// stderrBuffer keeps the newest stderr bytes in a ring. The byte just
// before the ring tells us whether its first line is intact.
type stderrBuffer struct {
	data      []byte
	start     int
	discarded bool
	before    byte
}

func (b *stderrBuffer) reset() {
	*b = stderrBuffer{data: b.data[:0]}
}

func (b *stderrBuffer) add(p []byte) {
	if b.data == nil {
		b.data = make([]byte, 0, maxStderrBytes)
	}
	n := min(len(p), maxStderrBytes-len(b.data))
	b.data = append(b.data, p[:n]...)
	p = p[n:]
	for len(p) > 0 {
		n = min(len(p), maxStderrBytes-b.start)
		b.discarded = true
		b.before = b.data[b.start+n-1]
		copy(b.data[b.start:], p[:n])
		b.start = (b.start + n) % maxStderrBytes
		p = p[n:]
	}
}

// firstLine finds a line start in chronological order. Treat CRLF as one
// separator even when the CR is just outside the ring.
func (b *stderrBuffer) firstLine() int {
	if !b.discarded {
		return 0
	}
	prev := b.before
	for i := range len(b.data) {
		ch := b.data[(b.start+i)%maxStderrBytes]
		if prev == '\n' || (prev == '\r' && ch != '\n') {
			return i
		}
		prev = ch
	}
	return len(b.data)
}

func (b *stderrBuffer) replay(dst io.Writer) {
	skip := b.firstLine()
	if skip == len(b.data) {
		// The entire ring belongs to one truncated line.
		io.WriteString(dst, "…")
		skip = 0
	}
	// Write the two spans without allocating another copy of the ring.
	first, second := b.data[b.start:], b.data[:b.start]
	if skip < len(first) {
		_, _ = dst.Write(first[skip:])
	} else {
		second = second[skip-len(first):]
	}
	if len(second) > 0 {
		_, _ = dst.Write(second)
	}
}

type stderrWriter struct{ capture *Capture }

func (w stderrWriter) Write(p []byte) (int, error) {
	return w.capture.write(p, true)
}

func (c *Capture) Write(p []byte) (int, error) {
	return c.write(p, false)
}

func (c *Capture) write(p []byte, isStderr bool) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// With separate writers, os/exec copies stdout and stderr concurrently.
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeLog(p)
	if isStderr {
		c.stderrOpen = p[len(p)-1] != '\n'
		if c.verbose {
			_, _ = c.stderr.Write(p)
		} else {
			c.stderrBuf.add(p)
		}
	} else if c.verbose {
		_, _ = c.console.Write(p)
	}
	if c.tty != nil {
		c.collect(p)
	}
	// Keep draining the child if recording fails, then report the log error
	// when the caller finalizes the capture.
	return len(p), nil
}

func (c *Capture) collect(p []byte) {
	var latest string
	for len(p) > 0 {
		i := bytes.IndexAny(p, "\r\n")
		if i < 0 {
			c.appendLine(p)
			break
		}
		c.appendLine(p[:i])
		if !(c.lastWasCR && i == 0 && p[i] == '\n') {
			if line := c.recordLine(); line != "" {
				latest = line
			}
		}
		c.lastWasCR = p[i] == '\r'
		p = p[i+1:]
	}
	c.display(latest)
}

func (c *Capture) appendLine(p []byte) {
	if len(p) > 0 {
		c.lastWasCR = false
	}
	n := min(len(p), maxLineBytes-len(c.line))
	c.line = append(c.line, p[:n]...)
	c.truncated = c.truncated || n < len(p)
}

// recordLine returns the trimmed progress text.
func (c *Capture) recordLine() string {
	line := strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, ansi.Strip(string(c.line)))
	if c.truncated {
		line += "…"
	}
	c.line = c.line[:0]
	c.truncated = false
	return strings.TrimLeftFunc(line, func(r rune) bool {
		return r == '-' || unicode.IsSpace(r)
	})
}

func (c *Capture) finishLine() {
	if len(c.line) > 0 {
		c.display(c.recordLine())
	}
	c.lastWasCR = false
}

func (c *Capture) display(line string) {
	if c.tty == nil || line == "" {
		return
	}
	width, _, err := term.GetSize(int(c.tty.Fd()))
	if err != nil || width < 2 {
		return
	}
	line = ansi.Truncate(line, width-1, "…")
	if c.styleProgress != nil {
		line = c.styleProgress(line)
	}
	fmt.Fprintf(c.console, "\r\x1b[2K%s", line)
	c.painted = true
}

// ClearProgress removes the live row, so that other output can use the line.
func (c *Capture) ClearProgress() {
	c.finishLine()
	if c.painted {
		fmt.Fprint(c.console, "\r\x1b[2K")
		c.painted = false
	}
}

// ShowCommandFailure reports a failed subprocess before a recovery prompt.
// A validation error without a failed command already carries its own details.
func (c *Capture) ShowCommandFailure() {
	if !c.commandFailed || c.failureShown || c.verbose {
		return
	}
	c.ClearProgress()
	if err := c.showFailure(); err != nil {
		fmt.Fprintln(c.stderr, err)
		return
	}
	c.failureShown = true
}

// Finish clears progress and reports a failure before the caller closes the log.
func (c *Capture) Finish(failed bool) error {
	c.ClearProgress()
	if failed && !c.failureShown {
		if err := c.showFailure(); err != nil {
			return errors.Join(c.logErr, err)
		}
	}
	if failed && !c.verbose {
		fmt.Fprintln(c.stderr) // Separate the full log hint from the report.
	}
	return c.logErr
}

func (c *Capture) showFailure() error {
	if !c.verbose && len(c.stderrBuf.data) > 0 {
		c.stderrBuf.replay(c.stderr)
	}
	if c.stderrOpen && (c.verbose || len(c.stderrBuf.data) > 0) {
		fmt.Fprintln(c.stderr)
	}
	if c.verbose {
		return nil
	}

	// Ninja can send compiler errors to stdout while EIM prints only a generic
	// failure on stderr. Scan both streams, even when stderr was nonempty.
	info, err := c.log.Stat()
	if err != nil {
		return err
	}
	log := io.NewSectionReader(c.log, c.scanStart, info.Size()-c.scanStart)
	if err := writeBuildErrors(c.stderr, log); err != nil {
		return fmt.Errorf("reading build diagnostics: %w", err)
	}
	c.scanStart = info.Size()
	return nil
}
