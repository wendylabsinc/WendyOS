package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/agent/ipcam"
	"github.com/wendylabsinc/wendy/go/internal/agent/realsense"
	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
)

const maxCameraErrorDetail = 4096

// gstCameraPipelineError keeps the capture diagnostic available to remote callers.
// Device paths and element names identify what failed; this local-camera pipeline
// contains no credentials. Redact URL credentials defensively and keep the status
// bounded and safe to print in a terminal.
func gstCameraPipelineError(devicePath, encoder, stderr string, waitErr, runErr error) error {
	if runErr == nil {
		if waitErr == nil || !exitedOnError(waitErr) {
			return nil
		}
		if isBusyStderr(stderr, devicePath) {
			return errCameraInUse(devicePath)
		}
		runErr = status.Error(codes.Internal, "GStreamer pipeline failed")
	}

	msg := fmt.Sprintf("%s for camera %s using %s", status.Convert(runErr).Message(), devicePath, encoder)
	if exitedOnError(waitErr) {
		msg += ": " + waitErr.Error()
	}
	detail := ipcam.RedactText(stderr)
	detail = strings.Join(strings.Fields(detail), " ")
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, detail)
	if len(detail) > maxCameraErrorDetail {
		// Do not cut a UTF-8 character in half in a protobuf string.
		detail = strings.ToValidUTF8(detail[:maxCameraErrorDetail], "") + "... [truncated]"
	}
	if detail != "" {
		msg += ": " + detail
	} else {
		msg += "; GStreamer produced no error output"
	}
	msg += ". Run `wendy device logs --tail 50` for agent logs."
	return status.Error(status.Code(runErr), msg)
}

// reasonCameraInUse is the ErrorInfo reason for a camera another process holds AND that
// could not be read through the PipeWire graph either -- reaching it means sharing was
// unavailable, not that a camera inherently allows one consumer.
const reasonCameraInUse = streamreason.CameraInUse

// errCameraInUse reports contention as a FailedPrecondition: the device is
// healthy, its state is wrong, and the caller can retry once the holder stops.
// When the agent can tell what is likely holding the node, the message and
// the "hint" metadata say so -- see cameraHolderHint.
func errCameraInUse(devicePath string) error {
	msg := fmt.Sprintf("camera %s is already in use by another application on this device", devicePath)
	metadata := map[string]string{"device": devicePath}
	if hint := cameraHolderHint(devicePath); hint != "" {
		msg += ". " + hint
		metadata["hint"] = hint
	}
	return streamreason.New(codes.FailedPrecondition, msg, reasonCameraInUse, metadata)
}

// cameraHolderHint names what is likely holding a node the agent could not
// claim, when the agent can tell. On a RealSense that is an app using the
// vendor SDK, which claims every node of the camera at once; colour is shared
// with calibrated frame streams through the camera hub, but the depth node is
// also held by the agent's own Z16 capture while such a stream runs
// (realsense_source.go). "Another application" alone would leave the operator
// guessing between the two. A seam so it can be answered without a sysfs.
var cameraHolderHint = func(devicePath string) string {
	name, err := os.ReadFile(filepath.Join("/sys/class/video4linux", filepath.Base(devicePath), "name"))
	if err != nil {
		return ""
	}
	if !strings.Contains(strings.ToLower(string(name)), "realsense") {
		return ""
	}
	hint := "This is a RealSense node, and an app using the vendor SDK (librealsense) claims every node of the camera"
	if isRealSenseDepthNode(devicePath) {
		hint += "; this depth node is also held by a calibrated frame stream (`wendy device camera frames`) for as long as one runs"
	}
	return hint
}

func isRealSenseDepthNode(devicePath string) bool {
	cams, err := realsense.Detect("")
	if err != nil {
		return false
	}
	for _, cam := range cams {
		if filepath.Base(cam.DepthNode) == filepath.Base(devicePath) {
			return true
		}
	}
	return false
}

// isCameraInUse reports whether err is the contention error above.
func isCameraInUse(err error) bool {
	return streamreason.Has(err, reasonCameraInUse)
}

// isBusyErrno reports whether a syscall failed because the device is claimed.
func isBusyErrno(err error) bool {
	return errors.Is(err, unix.EBUSY)
}

// retryWhileBusy re-runs op once, briefly, while it reports EBUSY, so a holder that is closing
// the device gets a moment; against one that stays, retrying cannot succeed. A hub's capture
// starts after the hub's earlier one has released the device (holdCamera), so its holder is
// another process: another client's, or PipeWire still keeping the camera it opened for the
// agent, which the start waits for (awaitOwnCameraRelease). A depth capture (captureDepthZ16)
// takes no such turn, and its holder can be the agent's own earlier capture of the node.
func retryWhileBusy(ctx context.Context, op func() unix.Errno) unix.Errno {
	const (
		retries = 1
		delay   = 150 * time.Millisecond
	)
	errno := op()
	for i := 0; i < retries && isBusyErrno(errno); i++ {
		select {
		case <-ctx.Done():
			// Not the stale EBUSY: a shutdown mid-retry must not read as contention.
			return unix.ECANCELED
		case <-time.After(delay):
		}
		errno = op()
	}
	return errno
}

// busyPhrases are how the capture elements word contention. GStreamer reports it
// only as prose on stderr, and each library words it differently.
var busyPhrases = []string{
	"resource busy",               // kernel EBUSY text
	"is busy",                     // v4l2src: Device '/dev/video0' is busy
	"already in use",              // libcamera, Argus
	"failed to acquire camera",    // libcamera
	"cannot create camera device", // nvargus, sensor already claimed
}

// captureElements name the sources that read a camera. An encoder returns EBUSY in the
// same wording, so a busy phrase alone would blame the camera for a contended encoder.
var captureElements = []string{"v4l2src", "libcamerasrc", "nvarguscamerasrc", "pipewiresrc", "argus"}

// isBusyStderr reports whether captured stderr describes camera contention. Per error
// record: gst splits one failure across its "from element" line and the debug block below,
// while a warning it recovered from must not lend its element name to a later failure.
func isBusyStderr(stderr, devicePath string) bool {
	device := strings.ToLower(devicePath)
	for _, record := range errorRecords(strings.ToLower(stderr)) {
		// A warning gst recovered from did not kill the pipeline; only marked errors and
		// marker-less records (often the only evidence there is) can convict.
		if strings.HasPrefix(strings.TrimSpace(record), "warn") {
			continue
		}
		if !containsAny(record, busyPhrases) {
			continue
		}
		if namesDevice(record, device) || containsAny(record, captureElements) {
			return true
		}
	}
	return false
}

// exitedOnError reports whether the process failed by itself rather than being killed
// during teardown. streamGStreamer always signals the pipeline, so a non-nil Wait error
// proves nothing on its own.
func exitedOnError(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok {
		return false
	}
	return !ws.Signaled() || ws.Signal() != syscall.SIGKILL
}

// errorRecords splits already-lowercased gst stderr at each error or warning marker,
// keeping a message and the debug block that explains it together as one unit.
//
// An unprefixed line joins the record before it: gst's "Additional debug info" block carries
// the decisive text and has no marker of its own.
func errorRecords(stderr string) []string {
	var records []string
	var cur strings.Builder
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "error") || strings.HasPrefix(trimmed, "warn") {
			if cur.Len() > 0 {
				records = append(records, cur.String())
				cur.Reset()
			}
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
	}
	if cur.Len() > 0 {
		records = append(records, cur.String())
	}
	return records
}

// namesDevice reports whether s mentions exactly devicePath. A plain substring test
// would let /dev/video1 match /dev/video11 — on a Pi that is the H.264 encoder, so a
// contended encoder would be blamed on the camera.
func namesDevice(s, devicePath string) bool {
	if devicePath == "" {
		return false
	}
	for i := 0; i+len(devicePath) <= len(s); {
		j := strings.Index(s[i:], devicePath)
		if j < 0 {
			return false
		}
		end := i + j + len(devicePath)
		if end == len(s) || s[end] < '0' || s[end] > '9' {
			return true
		}
		i = end
	}
	return false
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
