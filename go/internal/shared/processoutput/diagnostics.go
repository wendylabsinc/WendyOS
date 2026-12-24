//go:build darwin || linux || windows

package processoutput

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

var (
	compilerError = regexp.MustCompile(`:[0-9]+(:[0-9]+)?:[ \t]+(fatal )?error:`)
	sourceLine    = regexp.MustCompile(`^\s*([0-9]+\s*)?\|`)
	caretLine     = regexp.MustCompile(`^\s*~*\^`)
	linkerError   = regexp.MustCompile(`:\s*(undefined reference to |multiple definition of |cannot find -l|region .* overflowed by |` +
		`(.*\.elf )?section .* will not fit in region |error: (undefined symbol|duplicate symbol):)`)
	cmakeError = regexp.MustCompile(`^CMake Error(:| at | in )`)
	cmakeBody  = regexp.MustCompile(`^(  |\t|Call Stack \(most recent call first\):)`)
)

// writeBuildErrors streams matching blocks in log order without buffering the
// whole log. A long compiler invocation must not stop the scan at the next error.
func writeBuildErrors(dst io.Writer, log io.Reader) error {
	in := bufio.NewReaderSize(log, 64<<10)
	report := diagnosticReport{out: bufio.NewWriter(dst)}
	var continuation bool
	for {
		raw, more, err := in.ReadLine()
		if err == io.EOF {
			return report.out.Flush()
		}
		if err != nil {
			return err
		}
		if !continuation {
			line := ansi.Strip(string(raw))
			if more {
				line += "…"
			}
			for part := range strings.SplitSeq(line, "\r") {
				report.scan(part)
			}
		}
		continuation = more
	}
}

type diagnosticReport struct {
	out     *bufio.Writer
	started bool
	block   int
	source  string // A possible Clang source line, pending a caret.
	blank   bool   // Keep blank lines inside a CMake message, not after it.
}

func (r *diagnosticReport) scan(line string) {
	const (
		none = iota
		compiler
		linker
		cmake
	)
	switch {
	case compilerError.MatchString(line):
		r.block = compiler
	case cmakeError.MatchString(line):
		r.block = cmake
	case linkerError.MatchString(line):
		r.block = linker
	case r.block == compiler && sourceLine.MatchString(line):
		// GCC prefixes both the source and the caret with a gutter.
	case r.block == compiler && caretLine.MatchString(line):
		if r.source != "" {
			fmt.Fprintln(r.out, r.source)
		}
		r.block = none
	case r.block == compiler && r.source == "" && line != "":
		r.source = line
		return
	case r.block == linker && (strings.Contains(line, "first defined here") || strings.HasPrefix(line, ">>> ")):
		// A related definition or reference location.
	case r.block == cmake && strings.TrimSpace(line) == "":
		r.blank = true
		return
	case r.block == cmake && cmakeBody.MatchString(line):
		if r.blank {
			fmt.Fprintln(r.out)
		}
	default:
		r.block = none
		r.source = ""
		r.blank = false
		return
	}
	r.source = ""
	r.blank = false
	if !r.started {
		fmt.Fprintln(r.out, "\nerrors found in the log:")
		r.started = true
	}
	fmt.Fprintln(r.out, line)
}
