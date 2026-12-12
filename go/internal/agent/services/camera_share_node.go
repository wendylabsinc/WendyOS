package services

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// The writer side of an app's camera share node.
//
// Each camera app gets its own v4l2loopback node (the "share node"), and the
// agent keeps it open as the node's writer. The sequence below follows what was
// measured against the real module:
//
//   - On a node that has never had a writer, a reader's STREAMON fails with EIO
//     until a writer has run STREAMON on the OUTPUT side; STREAMON with no
//     buffer queued is enough. With announce_all_caps=1 the node always
//     announces CAPTURE, and the writer's format plus keep_format is what makes
//     the declared mode readable, including while the writer is away.
//   - The same descriptor serves writing and the event subscription.
//   - v4l2loopback's client-usage event reports how many readers are
//     streaming. There is one pending event per subscription (the newest
//     overwrites), and SEND_INITIAL delivers the current count at subscribe.
//   - fresh_start is required: each CAPTURE STREAMON waits for a new producer
//     frame instead of replaying the ring from an earlier reader. Sharing is
//     refused on modules without that control; the real camera remains usable.

const (
	// vidiocSubscribeEvent is _IOW('V', 90, struct v4l2_event_subscription).
	vidiocSubscribeEvent = 0x4020565A
	// vidiocDqevent is _IOR('V', 89, struct v4l2_event), 136 bytes.
	vidiocDqevent = 0x80885659

	// v4l2EventClientUsage is V4L2_EVENT_PRIVATE_START + 0x08E00000 + 1: the
	// v4l2loopback event that carries the number of streaming clients.
	v4l2EventClientUsage = 0x10E00001
	// v4l2EventSubFlSendInitial is V4L2_EVENT_SUB_FL_SEND_INITIAL.
	v4l2EventSubFlSendInitial = 1

	// vidiocSCtrl is _IOWR('V', 28, struct v4l2_control), 8 bytes.
	vidiocSCtrl = 0xC008561C
	// vidiocGCtrl is _IOWR('V', 27, struct v4l2_control), 8 bytes.
	vidiocGCtrl = 0xC008561B
	// v4l2LoopbackCidKeepFormat is V4L2LOOPBACK_CID_BASE+0 ("keep_format").
	v4l2LoopbackCidKeepFormat = 0x0098f900
	// Wendy fresh_start starts each reader at the next real producer frame.
	v4l2LoopbackCidFreshStart = 0x0098f904

	// shareNodeBuffers is how many OUTPUT buffers the writer round-robins.
	shareNodeBuffers = 2

	// v4l2BufTypeVideoOutput is V4L2_BUF_TYPE_VIDEO_OUTPUT.
	v4l2BufTypeVideoOutput = 2
	// v4l2BufFlagTimestampCopy is V4L2_BUF_FLAG_TIMESTAMP_COPY: the buffer's
	// timestamp is the writer's, which is how a reader tells it from the
	// module's own clock.
	v4l2BufFlagTimestampCopy = 0x00004000

	// v4l2EventCountOffset and v4l2EventPendingOffset locate the client count
	// (first word of the event union, which starts at 8 on 64-bit) and the
	// number of events still queued behind this one in struct v4l2_event.
	v4l2EventCountOffset   = 8
	v4l2EventPendingOffset = 72
)

// v4l2EventSubscription matches struct v4l2_event_subscription (32 bytes).
type v4l2EventSubscription struct {
	Type  uint32
	ID    uint32
	Flags uint32
	_     [5]uint32
}

// v4l2Control matches struct v4l2_control (8 bytes).
type v4l2Control struct {
	ID    uint32
	Value int32
}

// v4l2Event is a struct v4l2_event (136 bytes), read through offsets like
// v4l2Buf so Go's layout rules never matter.
type v4l2Event [136]byte

var (
	_ [32 - unsafe.Sizeof(v4l2EventSubscription{})]byte
	_ [unsafe.Sizeof(v4l2EventSubscription{}) - 32]byte
	_ [136 - unsafe.Sizeof(v4l2Event{})]byte
	_ [unsafe.Sizeof(v4l2Event{}) - 136]byte
)

// The length (offset 72), bytesused (8) and field (16) members of struct
// v4l2_buffer.
func v4l2BufLength(b *v4l2Buf) uint32          { return *(*uint32)(unsafe.Pointer(&b[72])) }
func v4l2BufSetBytesUsed(b *v4l2Buf, n uint32) { *(*uint32)(unsafe.Pointer(&b[8])) = n }
func v4l2BufSetField(b *v4l2Buf, field uint32) { *(*uint32)(unsafe.Pointer(&b[16])) = field }

func (e *v4l2Event) count() uint32   { return *(*uint32)(unsafe.Pointer(&e[v4l2EventCountOffset])) }
func (e *v4l2Event) pending() uint32 { return *(*uint32)(unsafe.Pointer(&e[v4l2EventPendingOffset])) }

// shareNodeIO is what the pump needs of a share node.
//
// Contract: Counts reports how many readers are streaming (newest value only;
// the channel closes when the node goes away or the writer is closed).
// WriteFrame may be called concurrently with Close; after Close they fail with an error. Close is idempotent and
// every call returns the first call's result.
type shareNodeIO interface {
	Counts() <-chan uint32
	WriteFrame(data []byte, stamp shareFrameStamp) error
	// Mode is the mode the node took: the one it was opened in, with the
	// maximum frame size the kernel gave a compressed format.
	Mode() sharedMode
	Close() error
}

// shareFrameStamp is what one node buffer's timestamp field holds: the frame's
// capture time on the monotonic clock, or its sample ID.
type shareFrameStamp struct {
	captureMonoNs int64
	sampleID      uint64
	holdsSampleID bool
}

func stampWithCaptureTime(monoNs int64) shareFrameStamp {
	return shareFrameStamp{captureMonoNs: monoNs}
}

func stampWithSampleID(sampleID uint64) shareFrameStamp {
	return shareFrameStamp{sampleID: sampleID, holdsSampleID: true}
}

// v4l2loopback copies a writer's timestamp to readers only when it is not
// zero, and puts its own clock in a zero one, so sample ID 0 cannot be carried.
var errShareFrameWithoutSampleID = errors.New("the frame has no sample ID for the buffer timestamp to hold")

func (s shareFrameStamp) writeTo(buffer *v4l2Buf) error {
	if !s.holdsSampleID {
		buffer.setTimestampNanos(s.captureMonoNs)
		return nil
	}
	if s.sampleID == 0 {
		return errShareFrameWithoutSampleID
	}
	setLoopbackSampleID(buffer, s.sampleID)
	return nil
}

// openShareNode is a variable so the pump's tests can substitute a fake.
var openShareNode = openShareNodeV4L2

// A retained node can be checked without claiming its OUTPUT format/buffers.
var checkShareNodeFreshStart = checkShareNodeFreshStartV4L2

var errShareNodeClosed = errors.New("share node writer is closed")

var errShareFrameTooLarge = errors.New("frame exceeds the node's maximum frame size")

var errShareFreshStartUnsupported = errors.New("the loopback module has no fresh_start support; update the WendyOS camera driver to share cameras")
var errShareFreshStartUnverified = errors.New("retained camera node cannot guarantee a fresh first frame")

// shareNodeWriter is the V4L2 implementation of shareNodeIO.
type shareNodeWriter struct {
	logger *zap.Logger
	path   string
	mode   sharedMode
	fd     int
	// ioctlFn replaces the ioctl syscall; tests set it.
	ioctlFn func(req uintptr, arg unsafe.Pointer) error

	// mu guards everything below and serialises writes against Close.
	mu        sync.Mutex
	buffers   [][]byte
	next      int
	streaming bool
	oversized uint64
	closed    bool
	closeErr  error

	wakeR, wakeW int // wake pipe: a byte on wakeW ends the event goroutine
	counts       chan uint32
	done         chan struct{} // closed when the event goroutine has exited
}

// openShareNodeV4L2 opens path as a share node writer in mode. A nil logger is
// treated as zap.NewNop().
func openShareNodeV4L2(logger *zap.Logger, path string, mode sharedMode) (shareNodeIO, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if mode.pixelFormat() == 0 || mode.bufferBytes() <= 0 {
		return nil, fmt.Errorf("share node %s: no node can declare %s", path, mode)
	}
	// O_NOFOLLOW: the path is in the host's /dev, and the agent opens it as
	// root. A symlink planted there must be refused, not followed.
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("opening share node %s: %w", path, err)
	}
	w := &shareNodeWriter{logger: logger, path: path, mode: mode, fd: fd, wakeR: -1, wakeW: -1}
	if err := w.configure(); err != nil {
		_ = w.Close()
		return nil, err
	}
	return w, nil
}

func (w *shareNodeWriter) ioctl(req uintptr, arg unsafe.Pointer) error {
	if w.ioctlFn != nil {
		return w.ioctlFn(req, arg)
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(w.fd), req, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}

func (w *shareNodeWriter) requireFreshStart() error {
	fresh := v4l2Control{ID: v4l2LoopbackCidFreshStart, Value: 1}
	if err := w.ioctl(vidiocSCtrl, unsafe.Pointer(&fresh)); err != nil {
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY) {
			err = errors.Join(errShareFreshStartUnsupported, err)
		}
		return fmt.Errorf("camera sharing unavailable: %s requires the Wendy v4l2loopback fresh_start control: %w", w.path, err)
	}
	return nil
}

func checkShareNodeFreshStartV4L2(path string) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("opening retained share node %s: %w", path, err)
	}
	defer unix.Close(fd)
	w := &shareNodeWriter{path: path, fd: fd}
	return w.checkFreshStart()
}

func (w *shareNodeWriter) checkFreshStart() error {
	fresh := v4l2Control{ID: v4l2LoopbackCidFreshStart}
	if err := w.ioctl(vidiocGCtrl, unsafe.Pointer(&fresh)); err != nil {
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY) {
			err = errors.Join(errShareFreshStartUnsupported, err)
		}
		return fmt.Errorf("checking fresh_start on %s: %w", w.path, err)
	}
	if fresh.Value != 1 {
		return fmt.Errorf("fresh_start is disabled on %s; its camera-sharing writer must reconnect before this node can be used", w.path)
	}
	return nil
}

func (w *shareNodeWriter) configure() error {
	// Refuse sharing before allocating or exposing buffers if this module can
	// replay old frames. The ordinary direct-camera fallback remains available.
	if err := w.requireFreshStart(); err != nil {
		return err
	}
	mode := w.mode

	var vfmt v4l2Format
	vfmt.Type = v4l2BufTypeVideoOutput
	vfmt.Width = mode.Width
	vfmt.Height = mode.Height
	vfmt.PixelFormat = mode.pixelFormat()
	vfmt.Field = v4l2FieldNone
	vfmt.BytesPerLine = mode.BytesPerLine
	vfmt.SizeImage = uint32(mode.bufferBytes())
	if err := w.ioctl(vidiocSFmt, unsafe.Pointer(&vfmt)); err != nil {
		return fmt.Errorf("VIDIOC_S_FMT on %s: %w", w.path, err)
	}
	// A picture's layout is exact. v4l2loopback sizes a compressed format's
	// image itself, whatever size was asked for, so the node's maximum frame
	// is the size it reports.
	layoutTaken := vfmt.BytesPerLine == mode.BytesPerLine && vfmt.SizeImage == uint32(mode.bufferBytes())
	if mode.compressed() {
		layoutTaken = vfmt.SizeImage > 0
	}
	if vfmt.Width != mode.Width || vfmt.Height != mode.Height || vfmt.PixelFormat != mode.pixelFormat() || !layoutTaken {
		return fmt.Errorf("share node %s took %dx%d %s (%d bytes per line, %d bytes) instead of %s",
			w.path, vfmt.Width, vfmt.Height, fourccName(vfmt.PixelFormat), vfmt.BytesPerLine, vfmt.SizeImage, mode)
	}
	if mode.compressed() {
		mode.MaxFrameBytes = vfmt.SizeImage
		w.mode = mode
	}

	// Best effort. A refusal leaves the driver's default interval, which is a
	// cosmetic difference for readers, never a correctness one.
	if mode.FPS > 0 {
		parm := v4l2StreamParm{Type: v4l2BufTypeVideoOutput, TpfNumerator: 1, TpfDenominator: mode.FPS}
		if err := w.ioctl(vidiocSParm, unsafe.Pointer(&parm)); err != nil {
			w.logger.Warn("VIDIOC_S_PARM refused on share node; it keeps the driver default interval",
				zap.String("device", w.path), zap.Stringer("mode", mode), zap.Error(err))
		}
	}
	// keep_format=1 (with the node's announce_all_caps=1 from EnsureShareNode)
	// keeps the node a capture device with this format while no writer streams,
	// so an app can open it during an agent restart. It is required, not best
	// effort: without it an app that opens the node in that window can
	// reformat it and force its format on the returning writer.
	keep := v4l2Control{ID: v4l2LoopbackCidKeepFormat, Value: 1}
	if err := w.ioctl(vidiocSCtrl, unsafe.Pointer(&keep)); err != nil {
		return fmt.Errorf("setting keep_format on %s: %w", w.path, err)
	}

	var req v4l2ReqBuffers
	req.Count = shareNodeBuffers
	req.Type = v4l2BufTypeVideoOutput
	req.Memory = v4l2MemoryMmap
	if err := w.ioctl(vidiocReqbufs, unsafe.Pointer(&req)); err != nil {
		return fmt.Errorf("VIDIOC_REQBUFS on %s: %w", w.path, err)
	}
	if req.Count == 0 {
		return fmt.Errorf("VIDIOC_REQBUFS on %s allocated no buffers", w.path)
	}
	for i := uint32(0); i < req.Count; i++ {
		var qbuf v4l2Buf
		qbuf.setIndex(i)
		qbuf.setType(v4l2BufTypeVideoOutput)
		qbuf.setMemory(v4l2MemoryMmap)
		if err := w.ioctl(vidiocQuerybuf, unsafe.Pointer(&qbuf)); err != nil {
			return fmt.Errorf("VIDIOC_QUERYBUF %d on %s: %w", i, w.path, err)
		}
		mem, err := unix.Mmap(w.fd, int64(qbuf.offset()), int(v4l2BufLength(&qbuf)),
			unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			return fmt.Errorf("mmap buffer %d on %s: %w", i, w.path, err)
		}
		w.buffers = append(w.buffers, mem)
		if len(mem) < mode.bufferBytes() {
			return fmt.Errorf("share node %s buffer %d holds %d bytes, a frame is up to %d", w.path, i, len(mem), mode.bufferBytes())
		}
	}

	// STREAMON with no buffer queued: a reader can then STREAMON, and it sees
	// the declared format (the node already announces CAPTURE through
	// announce_all_caps, and keep_format holds the format).
	bufType := int32(v4l2BufTypeVideoOutput)
	if err := w.ioctl(vidiocStreamon, unsafe.Pointer(&bufType)); err != nil {
		return fmt.Errorf("VIDIOC_STREAMON on %s: %w", w.path, err)
	}
	w.streaming = true

	sub := v4l2EventSubscription{Type: v4l2EventClientUsage, Flags: v4l2EventSubFlSendInitial}
	if err := w.ioctl(vidiocSubscribeEvent, unsafe.Pointer(&sub)); err != nil {
		return fmt.Errorf("VIDIOC_SUBSCRIBE_EVENT on %s: %w", w.path, err)
	}

	var pipe [2]int
	if err := unix.Pipe(pipe[:]); err != nil {
		return fmt.Errorf("wake pipe for %s: %w", w.path, err)
	}
	unix.CloseOnExec(pipe[0])
	unix.CloseOnExec(pipe[1])
	w.wakeR, w.wakeW = pipe[0], pipe[1]
	w.counts = make(chan uint32, 1)
	w.done = make(chan struct{})
	go func() {
		defer close(w.done)
		pumpShareEvents(w.logger, w.path, w.fd, w.wakeR, unix.POLLPRI, w.dequeueEvent, w.counts)
	}()
	return nil
}

// dequeueEvent runs one VIDIOC_DQEVENT: the client count and how many events
// are still queued.
func (w *shareNodeWriter) dequeueEvent(fd int) (count, pending uint32, err error) {
	var ev v4l2Event
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), vidiocDqevent, uintptr(unsafe.Pointer(&ev))); errno != 0 {
		err = errno
		return 0, 0, err
	}
	return ev.count(), ev.pending(), nil
}

// pumpShareEvents is the event goroutine's body. It waits on the node for
// wantEvents and on wakeFd for Close, drains every pending event on each wake
// and hands only the newest count to out, a channel of capacity 1 in which the
// newest value replaces an unread one. It is the only sender on out and closes
// it on every exit: a wake byte, POLLERR/POLLHUP/POLLNVAL, or a dequeue error
// (ENODEV when the node is removed). The reason for an exit that was not asked
// for is logged once before out closes.
func pumpShareEvents(logger *zap.Logger, path string, nodeFd, wakeFd int, wantEvents int16, dequeue func(fd int) (count, pending uint32, err error), out chan uint32) {
	defer close(out)
	fds := []unix.PollFd{
		{Fd: int32(nodeFd), Events: wantEvents},
		{Fd: int32(wakeFd), Events: unix.POLLIN},
	}
	const dead = unix.POLLERR | unix.POLLHUP | unix.POLLNVAL
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		if _, err := unix.Poll(fds, -1); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			logger.Warn("share node event poll failed; no more reader counts", zap.String("device", path), zap.Error(err))
			return
		}
		if fds[1].Revents != 0 {
			return
		}
		if fds[0].Revents&dead != 0 {
			logger.Info("share node went away; no more reader counts",
				zap.String("device", path), zap.Int16("revents", fds[0].Revents))
			return
		}
		if fds[0].Revents&wantEvents == 0 {
			continue
		}
		var newest uint32
		got := false
		for {
			count, pending, err := dequeue(nodeFd)
			if err != nil {
				if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EINTR) {
					break // nothing (more) queued
				}
				if errors.Is(err, unix.ENODEV) {
					logger.Info("share node removed; no more reader counts", zap.String("device", path))
				} else {
					logger.Warn("share node event dequeue failed; no more reader counts", zap.String("device", path), zap.Error(err))
				}
				return
			}
			newest, got = count, true
			if pending == 0 {
				break
			}
		}
		if !got {
			continue
		}
		select {
		case out <- newest:
		default:
			select {
			case <-out: // drop the unread older value
			default:
			}
			out <- newest // cannot block: this goroutine is the only sender
		}
	}
}

func (w *shareNodeWriter) Counts() <-chan uint32 { return w.counts }

func (w *shareNodeWriter) Mode() sharedMode { return w.mode }

// WriteFrame queues one frame. A picture must be exactly the mode's frame
// size. A compressed frame may be any size up to the maximum the node took; a
// larger one is dropped and counted (errShareFrameTooLarge).
func (w *shareNodeWriter) WriteFrame(data []byte, stamp shareFrameStamp) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case !w.mode.compressed() && len(data) != w.mode.frameBytes():
		return fmt.Errorf("share node %s: frame is %d bytes, mode %s needs %d", w.path, len(data), w.mode, w.mode.frameBytes())
	case w.mode.compressed() && len(data) == 0:
		return fmt.Errorf("share node %s: frame is empty", w.path)
	case w.mode.compressed() && len(data) > int(w.mode.MaxFrameBytes):
		w.oversized++
		return fmt.Errorf("share node %s: %w: %d bytes, the maximum is %d; dropped %d so far",
			w.path, errShareFrameTooLarge, len(data), w.mode.MaxFrameBytes, w.oversized)
	}
	return w.queueLocked(data, stamp)
}

func (w *shareNodeWriter) oversizedFrames() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.oversized
}

// queueLocked copies data into the next ring buffer and queues it. w.mu is held.
func (w *shareNodeWriter) queueLocked(data []byte, stamp shareFrameStamp) error {
	if w.closed {
		return errShareNodeClosed
	}
	if len(w.buffers) == 0 {
		return fmt.Errorf("share node %s has no buffers", w.path)
	}
	idx := w.next

	var qbuf v4l2Buf
	qbuf.setIndex(uint32(idx))
	qbuf.setType(v4l2BufTypeVideoOutput)
	qbuf.setMemory(v4l2MemoryMmap)
	v4l2BufSetBytesUsed(&qbuf, uint32(len(data)))
	v4l2BufSetField(&qbuf, v4l2FieldNone)
	qbuf.setFlags(v4l2BufFlagTimestampCopy)
	if err := stamp.writeTo(&qbuf); err != nil {
		return fmt.Errorf("share node %s: %w", w.path, err)
	}
	copy(w.buffers[idx], data)
	if err := w.ioctl(vidiocQbuf, unsafe.Pointer(&qbuf)); err != nil {
		return fmt.Errorf("VIDIOC_QBUF on %s: %w", w.path, err)
	}
	w.next = (idx + 1) % len(w.buffers)
	return nil
}

// Close stops the event goroutine, turns the stream off, unmaps the buffers
// and closes the node. It is idempotent: concurrent and repeated calls wait for
// the first to finish and return its result. In-flight writes complete first;
// later ones fail with errShareNodeClosed.
func (w *shareNodeWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return w.closeErr
	}
	w.closed = true

	var firstErr error
	note := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// The goroutine must be gone before the descriptor is closed under it.
	if w.done != nil {
		if w.wakeW >= 0 {
			_, _ = unix.Write(w.wakeW, []byte{1})
		}
		<-w.done
	}
	if w.fd >= 0 {
		if w.streaming {
			bufType := int32(v4l2BufTypeVideoOutput)
			if err := w.ioctl(vidiocStreamoff, unsafe.Pointer(&bufType)); err != nil {
				note(fmt.Errorf("VIDIOC_STREAMOFF on %s: %w", w.path, err))
			}
			w.streaming = false
		}
		for _, mem := range w.buffers {
			note(unix.Munmap(mem))
		}
		w.buffers = nil
		note(unix.Close(w.fd))
		w.fd = -1
	}
	for _, p := range []*int{&w.wakeR, &w.wakeW} {
		if *p >= 0 {
			_ = unix.Close(*p)
			*p = -1
		}
	}
	w.closeErr = firstErr
	return firstErr
}
