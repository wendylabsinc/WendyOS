package services

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

func jpegRangeLayer(t *testing.T, gst string, width, height uint32) *derivedLayer {
	t.Helper()
	layer, err := newDerivedLayer(derivedLayerConfig{
		format: videoCodecMJPEG, gstPath: gst, width: width, height: height, framerate: 4,
		available: map[string]bool{"gdpdepay": true, "gdppay": true, "jpegdec": true, "h264parse": true, "v4l2h264enc": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

func TestJPEGRangeConversionOnlyOnV4L2EncoderBranch(t *testing.T) {
	withMJPEGProbe(t, func(string, uint32, uint32) bool { return true })
	req := &agentpb.StreamVideoRequest{Width: 640, Height: 480}
	capture := func(encoder string, pw pipeWireSource, hasJPEG bool) []string {
		t.Helper()
		elements := pipewireElements()
		elements["jpegdec"] = hasJPEG
		args, err := buildGStreamerArgs("gst", "/dev/video99999", req, encoder, true, camera.TransportUSB, "", pw, elements)
		if err != nil {
			t.Fatal(err)
		}
		return args
	}
	feed, err := planSharedJPEGPipeline("gst", "", req, gstEncoderResult{element: "v4l2h264enc"}, sharedCameraJPEG{width: 1280, height: 960})
	if err != nil {
		t.Fatal(err)
	}
	layer := jpegRangeLayer(t, "gst", req.Width, req.Height)
	size := appconfig.CameraSize{Width: req.Width, Height: req.Height}
	for name, args := range map[string][]string{
		"camera":   capture("v4l2h264enc", pipeWireSource{}, true),
		"PipeWire": capture("v4l2h264enc", pipeWireSource{serial: testPWSerial, jpeg: true}, true),
		"feed":     feed.args,
		"derived":  layer.pipelineArgs(pipelineShape{encode: true, pixels: true, v4l2Size: size}),
	} {
		pipeline := strings.Join(args, " ")
		const want = "videoconvert ! video/x-raw,format=RGBx ! videoconvert ! video/x-raw,format={I420,NV12},colorimetry=bt601 ! v4l2h264enc"
		if !strings.Contains(pipeline, want) || strings.Count(pipeline, "colorimetry=") != 1 {
			t.Errorf("%s must convert only the encoder input to limited range: %s", name, pipeline)
		}
	}
	for name, args := range map[string][]string{
		"raw":      capture("v4l2h264enc", pipeWireSource{}, false),
		"PipeWire": capture("v4l2h264enc", pipeWireSource{serial: testPWSerial}, true),
		"software": capture("x264enc", pipeWireSource{}, true),
		"NVMM":     capture("nvv4l2h264enc", pipeWireSource{}, true),
		"pixels":   layer.pipelineArgs(pipelineShape{pixels: true}),
	} {
		if pipeline := strings.Join(args, " "); strings.Contains(pipeline, "colorimetry=") || strings.Contains(pipeline, "format=RGB") {
			t.Errorf("%s was given the JPEG range conversion: %s", name, pipeline)
		}
	}
}

// Inspect the bytes immediately before the hardware encoder. A caps change
// alone can label full-range YUV as limited without changing any samples.
func TestGStreamerJPEGRangeAtV4L2Encoder(t *testing.T) {
	gst, available, skip := derivedTestGStreamer(t)
	for _, element := range []string{"jpegdec", "gdpdepay", "gdppay", "videoconvert", "videoscale"} {
		if !available[element] {
			skip("missing GStreamer element " + element)
		}
	}
	const width, height = 256, 32
	bars := [...]color.YCbCr{
		{0, 128, 128}, {6, 128, 128}, {16, 128, 128}, {128, 128, 128},
		{235, 128, 128}, {255, 128, 128}, {90, 96, 192}, {155, 166, 72},
	}
	img := image.NewYCbCr(image.Rect(0, 0, width, height), image.YCbCrSubsampleRatio420)
	for y := range height {
		for x := range width {
			c := bars[x*len(bars)/width]
			img.Y[img.YOffset(x, y)] = c.Y
			i := img.COffset(x, y)
			img.Cb[i], img.Cr[i] = c.Cb, c.Cr
		}
	}
	var frame bytes.Buffer
	if err := jpeg.Encode(&frame, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	layer := jpegRangeLayer(t, gst, width, height)
	var input bytes.Buffer
	writer := gdpWriter{w: &input}
	if err := writer.streamHeader(layer.transform.inputCaps(width, height, layer.framerate)); err != nil {
		t.Fatal(err)
	}
	if err := writer.buffer(1, frame.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"I420", "NV12"} {
		for _, scale := range []int{1, 2} {
			w, h := width/scale, height/scale
			shape := pipelineShape{encode: true}
			if scale > 1 {
				shape.encodeSize = appconfig.CameraSize{Width: uint32(w), Height: uint32(h)}
			}
			args := layer.pipelineArgs(shape)
			// Check the slow camera's keyframe controls before replacing the
			// encoder with the sink that reads the converted pixels.
			if !slices.Contains(args, `extra-controls="controls,h264_i_frame_period=2,video_gop_size=2"`) {
				t.Fatalf("4 fps JPEG pipeline lost its two-frame keyframe interval: %v", args)
			}
			pixels := v4l2EncoderFrame(t, args, format, input.Bytes())
			if len(pixels) != w*h*3/2 {
				t.Fatalf("expected %dx%d %s, got %d bytes", w, h, format, len(pixels))
			}
			// Sample each bar at its centre, clear of chroma resampling at
			// the edges. Limited-range luma spans 16..235 and chroma 16..240.
			for i, bar := range bars {
				x := (2*i + 1) * w / (2 * len(bars))
				y := (h/2)*w + x
				c := (h/4)*(w/2) + x/2
				u, v := w*h+c, w*h+w*h/4+c
				if format == "NV12" {
					u, v = w*h+2*c, w*h+2*c+1
				}
				got := [3]int{int(pixels[y]), int(pixels[u]), int(pixels[v])}
				want := [3]int{
					16 + (219*int(bar.Y)+127)/255,
					16 + (224*int(bar.Cb)+127)/255,
					16 + (224*int(bar.Cr)+127)/255,
				}
				for ch := range got {
					if d := got[ch] - want[ch]; d < -2 || d > 2 {
						t.Errorf("%dx%d %s: JPEG %v became %v, want %v within two levels", w, h, format, bar, got, want)
						break
					}
				}
			}
		}
	}
}

// Substitute a sink accepting one driver format. Leave the range unconstrained
// so only the production pipeline can set it.
func v4l2EncoderFrame(t *testing.T, args []string, format string, input []byte) []byte {
	t.Helper()
	at := slices.Index(args, "v4l2h264enc")
	if at < 0 {
		t.Fatalf("no V4L2 encoder in %v", args)
	}
	args = append(args[:at], "capsfilter", "caps=video/x-raw,format="+format, "!", "gdppay", "!", "fdsink", "fd=1")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stderr = bytes.NewReader(input), &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, stderr.String())
	}
	gdp := gdpReader{r: bytes.NewReader(out), maxPayload: maxRawFrameBytes}
	var caps string
	for {
		packet, err := gdp.next()
		if err != nil {
			t.Fatal(err)
		}
		switch packet.kind {
		case gdpPacketCaps:
			caps = string(packet.payload)
		case gdpPacketBuffer:
			if !strings.Contains(caps, "colorimetry=(string)bt601") {
				t.Errorf("expected limited-range %s, negotiated %s", format, caps)
			}
			return packet.payload
		}
	}
}
