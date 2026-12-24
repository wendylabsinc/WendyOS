package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/wendylabsinc/wendy/go/internal/shared/nativebuild"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectinput"
	"golang.org/x/term"
)

type fileSyncEntry = projectinput.SyncEntry

func nativeReporter(ctx context.Context) nativebuild.Reporter {
	out := runProgressWriter(ctx)
	tty := term.IsTerminal(int(os.Stdout.Fd())) && !detachedJSONRun(ctx)
	reporter := nativebuild.Reporter{
		Logf: cliLogln,
		Chunk: func(p nativebuild.TransferProgress) {
			printFileSyncProgress(out, tty, p.Name, p.FileSent, p.FileSize, p.TotalSent, p.Elapsed, p.Index, p.Count)
		},
	}
	if tty {
		reporter.FileDone = func() { fmt.Fprintln(out) }
	}
	return reporter
}

// printFileSyncProgress prints a single-line progress update for the current file.
// On a TTY it overwrites the current line; otherwise it prints a new line.
func printFileSyncProgress(out io.Writer, isTTY bool, name string, fileSent, fileTotal, totalSent int64, elapsed time.Duration, fileIdx, fileCount int) {
	pct := 0.0
	if fileTotal > 0 {
		pct = float64(fileSent) / float64(fileTotal) * 100
	}

	// Truncate long names.
	displayName := name
	const maxNameLen = 32
	if len(displayName) > maxNameLen {
		displayName = "..." + displayName[len(displayName)-maxNameLen+3:]
	}

	line := fmt.Sprintf("  %-36s %8s / %-8s %5.1f%% %9s   [%d/%d]",
		displayName,
		humanize.Bytes(uint64(fileSent)),
		humanize.Bytes(uint64(fileTotal)),
		pct,
		formatTransferRate(totalSent, elapsed),
		fileIdx, fileCount,
	)

	if isTTY {
		fmt.Fprintf(out, "\r\033[2K%s", line)
	} else {
		fmt.Fprintln(out, line)
	}
}

func formatTransferRate(bytesSent int64, elapsed time.Duration) string {
	if bytesSent <= 0 || elapsed <= 0 {
		return "0 B/s"
	}
	rate := float64(bytesSent) / elapsed.Seconds()
	if rate < 1 {
		return "<1 B/s"
	}
	return humanize.Bytes(uint64(rate)) + "/s"
}
