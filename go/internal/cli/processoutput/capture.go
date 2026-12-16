//go:build darwin || linux || windows

// Package processoutput captures subprocess output with an optional one-line display.
package processoutput

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

const (
	excerptLines = 200
	maxLineBytes = 16 * 1024
)

var errorWord = regexp.MustCompile(`(?i)\berror\b`)

// Capture writes the full byte stream to a log. Its caller must serialize
// writes. os/exec does this when stdout and stderr share the same Capture.
type Capture struct {
	console       io.Writer
	log           io.Writer
	logErr        error
	verbose       bool
	tty           *os.File
	painted       bool
	lineOpen      bool
	styleProgress func(string) string

	line       []byte
	truncated  bool
	lastWasCR  bool
	firstError string
	tail       [excerptLines]string
	lines      int
}

// New optionally styles the live terminal line with styleProgress.
func New(console, log io.Writer, verbose bool, styleProgress func(string) string) *Capture {
	c := &Capture{console: console, log: log, verbose: verbose, styleProgress: styleProgress}
	if file, ok := console.(*os.File); !verbose && ok && term.IsTerminal(int(file.Fd())) && os.Getenv("TERM") != "dumb" {
		c.tty = file
	}
	return c
}

// Run captures both streams and stops the build process tree on cancellation.
// cmd must be created with exec.CommandContext using ctx.
func (c *Capture) Run(ctx context.Context, cmd *exec.Cmd) error {
	configureCancellation(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdout, cmd.Stderr = c, c
	err := cmd.Run()
	c.finishLine()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// StartStep prints a heading and starts a fresh live row beneath it.
func (c *Capture) StartStep(heading string) {
	c.clearProgress()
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

func (c *Capture) writeLog(p []byte) {
	if len(p) > 0 {
		c.lineOpen = p[len(p)-1] != '\n'
	}
	if c.logErr == nil {
		_, c.logErr = c.log.Write(p)
	}
}

func (c *Capture) Write(p []byte) (int, error) {
	c.writeLog(p)
	if c.verbose {
		_, _ = c.console.Write(p)
	} else {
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

// recordLine saves the diagnostic text and returns the trimmed progress text.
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
	if c.firstError == "" && errorWord.MatchString(line) {
		c.firstError = line
		c.lines = 0
	}
	c.tail[c.lines%len(c.tail)] = line
	c.lines++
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

func (c *Capture) clearProgress() {
	c.finishLine()
	if c.painted {
		fmt.Fprint(c.console, "\r\x1b[2K")
		c.painted = false
	}
}

// Finish clears the progress line and shows a bounded excerpt on failure.
func (c *Capture) Finish(failed bool) error {
	c.clearProgress()
	if failed && !c.verbose {
		start := max(0, c.lines-len(c.tail))
		if start > 0 && c.firstError != "" {
			fmt.Fprintln(c.console, c.firstError)
			fmt.Fprintln(c.console, "…")
			start += 2
		}
		for i := start; i < c.lines; i++ {
			fmt.Fprintln(c.console, c.tail[i%len(c.tail)])
		}
	}
	return c.logErr
}
