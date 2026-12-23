//go:build (linux || darwin) && !android && !ios

package ros2camera

import (
	"runtime"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Use the software decoder from the system media stack. Bind only opaque
// handles and public functions: AVCodecContext, AVPacket and AVFrame layouts
// vary across releases. No native headers or codec executable are required.
func openH264Decoder() h264Decoder {
	names := []string{"libavcodec.so", "libavcodec.so.63", "libavcodec.so.62", "libavcodec.so.61",
		"libavcodec.so.60", "libavcodec.so.59", "libavcodec.so.58"}
	if runtime.GOOS == "darwin" {
		names = []string{"libavcodec.dylib", "/opt/homebrew/lib/libavcodec.dylib", "/usr/local/lib/libavcodec.dylib"}
	}
	for _, name := range names {
		lib, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			continue
		}
		if decode := bindH264Decoder(lib); decode != nil {
			return decode // Function pointers live for the lifetime of the agent.
		}
		_ = purego.Dlclose(lib)
	}
	return nil
}

func bindH264Decoder(lib uintptr) h264Decoder {
	var (
		find                               func(string) uintptr
		newContext                         func(uintptr) uintptr
		freeContext, freeFrame, freePacket func(*uintptr)
		set                                func(uintptr, string, string, int32) int32
		open                               func(uintptr, uintptr, uintptr) int32
		newFrame, newPacket                func() uintptr
		mallocZero                         func(uintptr) unsafe.Pointer
		free                               func(unsafe.Pointer)
		takeData                           func(uintptr, unsafe.Pointer, int32) int32
		send, receive                      func(uintptr, uintptr) int32
	)
	// Resolve libavutil through the codec's own dependencies to avoid
	// mixing incompatible versions when several are installed.
	for name, fn := range map[string]any{
		"avcodec_find_decoder_by_name": &find,
		"avcodec_alloc_context3":       &newContext, "avcodec_free_context": &freeContext,
		"av_opt_set": &set, "avcodec_open2": &open,
		"av_frame_alloc": &newFrame, "av_frame_free": &freeFrame,
		"av_packet_alloc": &newPacket, "av_packet_free": &freePacket,
		"av_mallocz": &mallocZero, "av_free": &free, "av_packet_from_data": &takeData,
		"avcodec_send_packet": &send, "avcodec_receive_frame": &receive,
	} {
		addr, err := purego.Dlsym(lib, name)
		if err != nil || addr == 0 {
			return nil
		}
		purego.RegisterFunc(fn, addr)
	}
	codec := find("h264")
	if codec == 0 {
		return nil
	}

	return func(data []byte) bool {
		ctx := newContext(codec)
		if ctx == 0 {
			return false
		}
		defer freeContext(&ctx)
		// The largest supported H.264 sample is 1280x720. Allow alignment,
		// limit decoder work and reject damage instead of concealing it.
		if set(ctx, "threads", "1", 0) < 0 || set(ctx, "max_pixels", "1048576", 0) < 0 ||
			set(ctx, "err_detect", "explode", 0) < 0 || open(ctx, codec, 0) < 0 {
			return false
		}
		frame, packet := newFrame(), newPacket()
		defer freeFrame(&frame)
		defer freePacket(&packet)
		if frame == 0 || packet == 0 {
			return false
		}
		// av_packet_from_data takes ownership of native storage on success.
		const padding = 64 // AV_INPUT_BUFFER_PADDING_SIZE
		buf := mallocZero(uintptr(len(data) + padding))
		if buf == nil {
			return false
		}
		copy(unsafe.Slice((*byte)(buf), len(data)), data)
		if takeData(packet, buf, int32(len(data))) < 0 {
			free(buf)
			return false
		}
		if send(ctx, packet) < 0 {
			return false // Draining after a decode error can return a gray frame.
		}
		rc := receive(ctx, frame)
		if rc == -int32(syscall.EAGAIN) {
			// A stream with frame reordering can delay even its first IDR.
			return send(ctx, 0) == 0 && receive(ctx, frame) == 0
		}
		return rc == 0
	}
}
