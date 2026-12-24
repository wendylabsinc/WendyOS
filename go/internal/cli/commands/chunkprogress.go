package commands

import (
	"fmt"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/projectpush"
)

type chunkPushSnapshot projectpush.Snapshot

type chunkPushProgress struct{ *projectpush.Progress }

func newChunkPushProgress() *chunkPushProgress {
	return &chunkPushProgress{projectpush.NewProgress()}
}

func (p *chunkPushProgress) Snapshot() chunkPushSnapshot {
	if p == nil {
		return chunkPushSnapshot{}
	}
	return chunkPushSnapshot(p.Progress.Snapshot())
}

// alreadyHasChunks is the chunk count the device reported already having,
// out of TotalChunks, when each layer was planned (TotalChunks-MissingChunks).
// It reflects the dedup/resume state observed at plan time and does not
// change as chunks are subsequently sent.
func (s chunkPushSnapshot) alreadyHasChunks() int {
	return s.TotalChunks - s.MissingChunks
}

// Bytes renders the snapshot as a tui.ByteProgress: bytes sent against bytes
// planned, at the cumulative average rate (SentBytes over Elapsed).
func (s chunkPushSnapshot) Bytes() tui.ByteProgress {
	var rate float64
	if secs := s.Elapsed.Seconds(); secs > 0 {
		rate = float64(s.SentBytes) / secs
	}
	return tui.ByteProgress{Current: s.SentBytes, Total: s.PlannedBytes, Rate: rate}
}

// Line renders the one-line live progress detail shown under a running step:
// the byte progress (percent/current/total/rate, via tui.ByteProgress) plus a
// parenthetical noting how much dedup or layer-reuse the device is giving
// this push, e.g.
//
//	"38%  98.4MB/259.1MB  8.0MB/s (device already has 1846/2258 chunks, 3 layers)"
//
// When there is no byte progress yet (nothing planned or sent), the leading
// byte-progress clause is omitted and only the parenthetical is shown. While
// the device prepares the image, the line reports the finished upload (or that
// there was nothing to upload) and the device's time so far.
func (s chunkPushSnapshot) Line() string {
	detail := fmt.Sprintf("device already has %d/%d chunks, %d layers", s.alreadyHasChunks(), s.TotalChunks, s.LayersReused)
	if s.Preparing {
		if s.SentChunks == 0 {
			// Resume: every chunk was already staged on the device.
			return fmt.Sprintf("nothing to upload; device preparing image for %s (%s)", formatChunkPushElapsed(s.DeviceTime), detail)
		}
		return fmt.Sprintf("uploaded %s in %s; device preparing image for %s (%s)",
			tui.ByteProgress{Current: s.SentBytes}.String(), formatChunkPushElapsed(s.UploadTime), formatChunkPushElapsed(s.DeviceTime), detail)
	}
	if bp := s.Bytes().String(); bp != "" {
		return bp + " (" + detail + ")"
	}
	return "(" + detail + ")"
}

// Summary renders the end-of-push resume-legibility line — the WDY-2431
// deliverable this aggregator exists for: what was actually sent, and how
// much of the push was NOT needed because the device (often left over from an
// interrupted prior attempt) already had the chunks, or whole layers outright.
//
//	"Sent 412 chunk(s) (98.4MB) in 12.3s; device already had 1846 chunk(s) and 3 full layer(s)."
//
// When nothing was sent, the whole push resolved from what the device already
// had: if any layers were even planned (chunked and checked), that reads as
// "all N chunks already on device"; if every layer was skipped whole by the
// layer-level pre-check (so no chunk-level plan exists at all), it reads
// purely in terms of reused layers instead.
func (s chunkPushSnapshot) Summary() string {
	already := s.alreadyHasChunks()
	var line string
	switch {
	case s.SentChunks > 0:
		// Once the upload has finished, report its time and rate, not the
		// whole push: device-side preparation gets its own sentence below.
		// The rate is a lower bound on the wire rate, since UploadTime also
		// covers host-side work that overlaps the upload.
		took, rate := s.Elapsed, ""
		if s.Uploaded {
			took = s.UploadTime
			if secs := s.UploadTime.Seconds(); secs > 0 {
				rate = fmt.Sprintf(" (%s/s)", tui.ByteProgress{Current: int64(float64(s.SentBytes) / secs)}.String())
			}
		}
		line = fmt.Sprintf("Sent %d chunk(s) (%s) in %s%s; device already had %d chunk(s) and %d full layer(s).",
			s.SentChunks, tui.ByteProgress{Current: s.SentBytes}.String(), formatChunkPushElapsed(took), rate, already, s.LayersReused)
	case s.TotalChunks == 0:
		line = fmt.Sprintf("All %d layer(s) already on device; nothing to send.", s.LayersReused)
	default:
		line = fmt.Sprintf("All %d chunk(s) already on device (%d full layer(s) reused).", already, s.LayersReused)
	}
	return line + s.deviceClause()
}

// deviceClause reports the device's share of the push, so a deploy slowed by
// device-side assembly and unpacking is not blamed on the network (WDY-3215).
func (s chunkPushSnapshot) deviceClause() string {
	if s.DeviceTime < 100*time.Millisecond {
		return ""
	}
	clause := fmt.Sprintf(" The device then took %s to prepare the image", formatChunkPushElapsed(s.DeviceTime))
	if s.DeviceTime >= 5*time.Second && s.DeviceTime >= 2*s.UploadTime {
		return clause + " (device-side work, not the network)."
	}
	return clause + "."
}

// Activity names what the push is waiting on, for the plain heartbeat line.
func (s chunkPushSnapshot) Activity() string {
	if s.Preparing {
		return "device preparing image"
	}
	return "sending chunks"
}

// formatChunkPushElapsed renders an elapsed duration to one decimal place
// ("12.3s"), rounding away the sub-millisecond noise a real time.Now()-derived
// Elapsed otherwise carries (e.g. "12.847293831s") — Duration.String() only
// trims trailing zeros, it doesn't round, so an unrounded Elapsed would blow
// past Summary()'s one-decimal example. Same %.1fs-after-rounding convention
// as tui's formatDuration (buildplain.go) and formatElapsedSeconds
// (helpers.go), for consistency with the rest of the CLI's elapsed-time text.
func formatChunkPushElapsed(d time.Duration) string {
	return fmt.Sprintf("%.1fs", d.Round(time.Millisecond).Seconds())
}
