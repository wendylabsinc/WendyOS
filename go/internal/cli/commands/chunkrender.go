package commands

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/imagebuild"

	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// chunkPushInteractiveTickInterval is how often the interactive progress bar
// polls chunkPushProgress for a fresh chunkPushSnapshot. There is no native
// event stream to drive it (unlike createContainerWithProgressTUI, which
// renders directly off CreateContainerWithProgress responses) — the push
// goroutines only mutate shared counters — so a ticker is the render loop.
const chunkPushInteractiveTickInterval = 200 * time.Millisecond

// chunkPushPlainHeartbeatInterval is the non-interactive heartbeat cadence. It
// is a variable so tests need not wait out tui.PlainHeartbeatInterval.
var chunkPushPlainHeartbeatInterval = tui.PlainHeartbeatInterval

// pushLayersWithProgress wraps the chunk push with live progress: a
// periodic heartbeat line on non-interactive terminals (CI/piped output,
// same shape as tui.NewBuildPlainRenderer's heartbeat), or an interactive
// Bubble Tea progress bar on a real terminal, mirroring
// createContainerWithProgressTUI's plain/interactive split. Either way, a
// resume-legible Summary() line is printed once the push completes.
// prepare, when non-nil, runs device-side image preparation concurrently
// with the upload (see pushLayersByChunksWithPrepare).
//
// A detached --json run keeps stdout for its single final result, so the
// plain heartbeat goes to stderr there; the interactive bar always renders
// to stderr.
//
// observe, when non-nil, receives the push's final snapshot — on failure too
// — so the caller can record upload and device timings (WDY-3215).
func pushLayersWithProgress(ctx context.Context, cs agentpb.WendyContainerServiceClient, layers []imagebuild.LocalLayer, prepare imagePrepareFunc, cfg chunkUploadConfig, observe func(chunkPushSnapshot)) ([]*agentpb.RunContainerLayerHeader, error) {
	prog := newChunkPushProgress()
	if observe != nil {
		defer func() {
			snap := prog.Snapshot()
			snap.Compressor = cfg.compressor
			observe(snap)
		}()
	}

	if !buildProgressInteractive() || detachedJSONRun(ctx) {
		out := buildProgressOut
		if detachedJSONRun(ctx) {
			out = runProgressWriter(ctx)
		}
		if isRobotTour(ctx) {
			fmt.Fprintln(out, "Preparing your robot app...")
		}
		stop := startChunkPushHeartbeatForTour(prog, out, chunkPushPlainHeartbeatInterval, isRobotTour(ctx))
		headers, err := pushLayersByChunksWithPrepareMode(ctx, cs, layers, prepare, nil, false, prog, cfg)
		stop()
		printChunkPushWarning(prog)
		if err != nil {
			return nil, err
		}
		if !isRobotTour(ctx) {
			cliLogln("%s", prog.Snapshot().Summary())
		}
		return headers, nil
	}

	// Interactive: mirror createContainerWithProgressTUI's shape — a
	// background goroutine does the real work and signals completion via
	// ProgressDoneMsg, cancellation on user quit ("q"/ctrl+c) propagates
	// through ctx, and the final summary prints after the program exits.
	pushCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	title := "Sending changed layers to device..."
	if isRobotTour(ctx) {
		title = "Preparing your robot app..."
	}
	bar := tui.NewProgress(title).WithoutErrorView()
	if progressHintsOff(ctx) {
		bar = bar.WithoutHints()
	}
	tp := tui.NewProgressProgram(bar)

	var (
		headers []*agentpb.RunContainerLayerHeader
		pushErr error
		done    = make(chan struct{})
	)
	go func() {
		defer close(done)
		h, err := pushLayersByChunksWithPrepareMode(pushCtx, cs, layers, prepare, nil, false, prog, cfg)
		headers, pushErr = h, err
		tp.Send(tui.ProgressDoneMsg{Err: err})
	}()

	go func() {
		ticker := time.NewTicker(chunkPushInteractiveTickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				snap := prog.Snapshot()
				msg := chunkPushUpdateMsg(snap)
				if isRobotTour(ctx) {
					msg = tourChunkPushUpdateMsg(snap)
				}
				tp.Send(msg)
			}
		}
	}()

	finalModel, err := tui.RunProgram(tp)
	if err != nil {
		cancel()
		<-done
		return nil, fmt.Errorf("progress TUI: %w", err)
	}
	if progressModelUserCancelled(finalModel) {
		cancel()
		<-done
		return nil, ErrUserCancelled
	}

	<-done
	printChunkPushWarning(prog)
	if pushErr != nil {
		return nil, pushErr
	}
	if !isRobotTour(ctx) {
		cliLogln("%s", prog.Snapshot().Summary())
	}
	return headers, nil
}

// printChunkPushWarning prints the note the push recorded (chunkPushProgress.Warn)
// after it, on success or failure: a failure may be the one it warned about.
func printChunkPushWarning(prog *chunkPushProgress) {
	if warning := prog.Snapshot().Warning; warning != "" {
		cliNotice("Warning: %s", warning)
	}
}

// startChunkPushHeartbeat starts a background goroutine that writes a
// heartbeat line to w every interval, carrying prog's current
// chunkPushSnapshot, so a long non-interactive chunk push visibly advances
// instead of going silent — the same purpose as, and same line shape as,
// tui.NewBuildPlainRenderer's running-step heartbeat
// ("  ...     <display>  <detail>  (<elapsed>)"):
//
//	...     sending chunks  38%  98.4MB/259.1MB  8.0MB/s (device already has 1846/2258 chunks, 3 layers)  (30.0s)
//
// The returned stop func halts the goroutine and blocks until it has fully
// exited — so once stop() returns, w will never receive another heartbeat
// write — and is safe to call multiple times (only the first call closes
// done). interval<=0 disables the heartbeat entirely (no goroutine starts;
// stop is then an immediate no-op), matching newBuildPlainRenderer's
// heartbeat<=0 case.
func startChunkPushHeartbeat(prog *chunkPushProgress, w io.Writer, interval time.Duration) (stop func()) {
	return startChunkPushHeartbeatForTour(prog, w, interval, false)
}

func startChunkPushHeartbeatForTour(prog *chunkPushProgress, w io.Writer, interval time.Duration, tour bool) (stop func()) {
	done := make(chan struct{})
	var stopOnce sync.Once

	if interval <= 0 {
		return func() { stopOnce.Do(func() { close(done) }) }
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				snap := prog.Snapshot()
				if tour {
					msg := tourChunkPushUpdateMsg(snap)
					detail := ""
					if !snap.Preparing && !snap.Prepared {
						detail = snap.Bytes().String()
					}
					fmt.Fprintf(w, "  %s %s (%s)\n", msg.Title, detail, formatChunkPushElapsed(snap.Elapsed))
				} else {
					fmt.Fprintf(w, "  ...     %s  %s  (%s)\n", snap.Activity(), snap.Line(), formatChunkPushElapsed(snap.Elapsed))
				}
			}
		}
	}()

	return func() {
		stopOnce.Do(func() { close(done) })
		<-stopped
	}
}

func tourChunkPushUpdateMsg(s chunkPushSnapshot) tui.ProgressUpdateMsg {
	msg := chunkPushUpdateMsg(s)
	msg.Detail = ""
	msg.Title = "Preparing your robot app..."
	if s.Preparing || s.Prepared {
		msg.Title = "Starting your robot app..."
	} else if s.PlannedBytes > 0 {
		msg.Title = "Transferring your robot app..."
		msg.Written, msg.Total = s.SentBytes, s.PlannedBytes
	}
	return msg
}

// chunkPushUpdateMsg renders a chunkPushSnapshot as a tui.ProgressUpdateMsg
// for the interactive progress bar. Percent is bytes sent over bytes
// planned, clamped to 1 so a snapshot taken between "last chunk sent" and
// "goroutine notices totals settled" never overshoots the bar; it is 0 (not
// NaN or a divide-by-zero panic) when nothing has been planned yet — the
// state of a fresh push before any layer's chunk-diff plan is known. Detail
// is the same live progress line the non-interactive heartbeat prints. Title
// switches to the device phase while the device prepares the image, since the
// bar is full by then; otherwise it stays empty, which keeps the program's
// own title.
func chunkPushUpdateMsg(s chunkPushSnapshot) tui.ProgressUpdateMsg {
	var percent float64
	if s.PlannedBytes > 0 {
		percent = float64(s.SentBytes) / float64(s.PlannedBytes)
		if percent > 1 {
			percent = 1
		}
	}
	msg := tui.ProgressUpdateMsg{
		Percent: percent,
		Detail:  s.Line(),
	}
	if s.Preparing {
		msg.Title = "Device preparing image..."
	}
	return msg
}
