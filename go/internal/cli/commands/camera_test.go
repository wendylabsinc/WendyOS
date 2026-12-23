package commands

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wendylabsinc/wendy/go/internal/shared/streamreason"
)

func TestCameraPipelineNoticesPlayerExitWhileWaitingForFrames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake player uses a shell script")
	}
	for _, exitCode := range []string{"0", "2"} {
		t.Run(exitCode, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "gst-launch-1.0"), []byte("#!/bin/sh\nexit "+exitCode+"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			release, finished := make(chan struct{}), make(chan struct{})
			err := playCameraPipeline(ctx, nil, false, func(io.Writer) error {
				defer close(finished)
				<-release
				return nil
			})
			close(release)
			<-finished
			if ctx.Err() != nil {
				t.Fatal("player exit did not stop playback")
			}
			if exitCode == "0" && err != nil {
				t.Fatal(err)
			}
			if exitCode == "2" && (err == nil || !strings.Contains(err.Error(), "GStreamer exited")) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// glimagesinkClosedReport is what gst-launch-1.0 printed on macOS when the
// player window was closed (WDY-3627).
const glimagesinkClosedReport = "ERROR: from element /GstPipeline:pipeline0/GstAutoVideoSink:autovideosink0/GstGLImageSinkBin:autovideosink0-actual-sink-glimage/GstGLImageSink:sink: Quit requested\n" +
	"Additional debug info:\n" +
	"../subprojects/gst-plugins-base/ext/gl/gstglimagesink.c(1951): gst_glimage_sink_show_frame (): /GstPipeline:pipeline0/GstAutoVideoSink:autovideosink0/GstGLImageSinkBin:autovideosink0-actual-sink-glimage/GstGLImageSink:sink\n"

func TestPlayerStderrRecognizesClosedWindow(t *testing.T) {
	const warning = "WARNING: from element /GstPipeline:pipeline0/GstH264Parse:h264parse0: Broken bit stream\n"
	for _, tc := range []struct {
		name, output, want string
		closed             bool
	}{
		{"macOS glimagesink", warning + glimagesinkClosedReport, warning, true},
		{"Linux xvimagesink",
			"ERROR: from element /GstPipeline:pipeline0/GstAutoVideoSink:autovideosink0/GstXvImageSink:autovideosink0-actual-sink-xvimage: Output window was closed\n" +
				"Additional debug info:\n../sys/xvimage/xvimagesink.c(587): gst_xv_image_sink_handle_xevents (): /GstPipeline:pipeline0\n",
			"", true},
		{"Windows d3d11videosink",
			"ERROR: from element /GstPipeline:pipeline0/GstAutoVideoSink:autovideosink0/GstD3D11VideoSink:autovideosink0-actual-sink-d3d11video: Output window was closed\r\n" +
				"Additional debug info:\r\n../sys/d3d11/gstd3d11videosink.cpp(1767): gst_d3d11_video_sink_show_frame (): /GstPipeline:pipeline0\r\n",
			"", true},
		{"real failure",
			"ERROR: from element /GstPipeline:pipeline0/avdec_h264:avdec_h264-0: Internal data stream error.\nAdditional debug info:\nstreaming stopped, reason error (-5)\n",
			"ERROR: from element /GstPipeline:pipeline0/avdec_h264:avdec_h264-0: Internal data stream error.\nAdditional debug info:\nstreaming stopped, reason error (-5)\n",
			false},
		{"unterminated last line", "ERROR: pipeline could not be constructed: no element \"avdec_h264\".",
			"ERROR: pipeline could not be constructed: no element \"avdec_h264\".", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			p := &playerStderr{out: &out}
			// The pipe hands output over in arbitrary pieces.
			for b := []byte(tc.output); len(b) > 0; {
				n := min(7, len(b))
				if _, err := p.Write(b[:n]); err != nil {
					t.Fatal(err)
				}
				b = b[n:]
			}
			p.flush()
			if got := out.String(); got != tc.want {
				t.Errorf("forwarded %q, want %q", got, tc.want)
			}
			if p.closedWindow() != tc.closed {
				t.Errorf("closedWindow = %v, want %v", p.closedWindow(), tc.closed)
			}
		})
	}
}

// fakePlayer installs a gst-launch-1.0 that runs script, for playCameraPipeline.
func fakePlayer(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake player uses a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gst-launch-1.0"), []byte("#!/bin/sh\n"+script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/bin:/usr/bin")
}

func TestCameraPipelineTreatsClosedWindowAsStop(t *testing.T) {
	report := strings.ReplaceAll(glimagesinkClosedReport, "\n", "\\n")
	for _, tc := range []struct {
		name   string
		player string
		// feed writes video until the player is gone, as a live stream does;
		// otherwise it waits for playback to end.
		writing bool
	}{
		{"waiting for frames", "printf 'warming up\\n" + report + "' >&2\nexit 1\n", false},
		// The failed write can be noticed before the player's exit is.
		{"while writing", "printf 'warming up\\n" + report + "' >&2\nexit 1\n", true},
		// A helper the player started may still hold its stderr.
		{"helper holds stderr", "sleep 10 &\nprintf 'warming up\\n" + report + "' >&2\nexit 1\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakePlayer(t, tc.player)
			for range 10 {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				var err error
				out := captureStderr(t, func() {
					err = playCameraPipeline(ctx, nil, false, func(w io.Writer) error {
						if !tc.writing {
							<-ctx.Done()
							return nil
						}
						for {
							if _, err := w.Write(make([]byte, 4096)); err != nil {
								return fmt.Errorf("writing to GStreamer: %w", err)
							}
						}
					})
				})
				timedOut := ctx.Err() != nil
				cancel()
				if timedOut {
					t.Fatal("closing the window did not stop playback")
				}
				if err != nil {
					t.Fatalf("error = %v", err)
				}
				if !strings.Contains(out, "warming up") || !strings.Contains(out, "Player window closed.") {
					t.Errorf("stderr = %q, want the player's earlier output and the closed-window note", out)
				}
				if strings.Contains(out, "Quit requested") || strings.Contains(out, "Additional debug info") {
					t.Errorf("stderr = %q, want GStreamer's closed-window report held back", out)
				}
				if !tc.writing {
					break
				}
			}
		})
	}
}

func TestCameraPipelineReportsRealPlayerFailure(t *testing.T) {
	fakePlayer(t, "echo 'ERROR: from element /GstPipeline:pipeline0/avdec_h264:avdec_h264-0: Internal data stream error.' >&2\nexit 1\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	out := captureStderr(t, func() {
		err = playCameraPipeline(ctx, nil, false, func(io.Writer) error {
			<-ctx.Done()
			return nil
		})
	})
	if ctx.Err() != nil {
		t.Fatal("player exit did not stop playback")
	}
	if err == nil || !strings.Contains(err.Error(), "GStreamer exited") {
		t.Fatalf("error = %v, want GStreamer exited", err)
	}
	if !strings.Contains(out, "Internal data stream error.") || strings.Contains(out, "Player window closed.") {
		t.Errorf("stderr = %q, want the player's error and no closed-window note", out)
	}
}

// Annex-B NAL header bytes (forbidden_zero | nal_ref_idc | nal_unit_type).
const (
	nalHdrSPS = 0x67 // sequence parameter set (type 7)
	nalHdrPPS = 0x68 // picture parameter set (type 8)
	nalHdrIDR = 0x65 // IDR slice (type 5) — a keyframe
	nalHdrP   = 0x41 // non-IDR slice (type 1)
)

// h264NAL builds an Annex-B NAL unit: a 4-byte start code, a header byte, then payload.
func h264NAL(header byte, payload ...byte) []byte {
	return append([]byte{0x00, 0x00, 0x00, 0x01, header}, payload...)
}

// joinBytes concatenates byte slices.
func joinBytes(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

type mockVideoStream struct {
	frames      []*agentpb.VideoFrame
	idx         int
	err         error
	errReturned bool
}

func (m *mockVideoStream) Recv() (*agentpb.VideoFrame, error) {
	if m.err != nil && !m.errReturned {
		m.errReturned = true
		return nil, m.err
	}
	if m.idx >= len(m.frames) {
		return nil, io.EOF
	}
	f := m.frames[m.idx]
	m.idx++
	return f, nil
}

func TestPipeVideoToStdout_WritesAllFrames(t *testing.T) {
	stream := &mockVideoStream{
		frames: []*agentpb.VideoFrame{
			{Data: []byte{0x00, 0x00, 0x00, 0x01}},
			{Data: []byte{0x41, 0x42, 0x43}},
		},
	}
	var buf bytes.Buffer
	if err := pipeVideoToStdout(stream, &buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expected := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x42, 0x43}
	if !bytes.Equal(buf.Bytes(), expected) {
		t.Errorf("got %v, want %v", buf.Bytes(), expected)
	}
}

func TestPipeVideoToStdout_EmptyStream(t *testing.T) {
	stream := &mockVideoStream{}
	var buf bytes.Buffer
	if err := pipeVideoToStdout(stream, &buf); err != nil {
		t.Fatalf("unexpected error for empty stream: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected empty output, got %d bytes", buf.Len())
	}
}

func TestPlaybackPipelineArgs_H264UsesTypefindNotBareCaps(t *testing.T) {
	args := playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_H264)
	joined := strings.Join(args, " ")

	// Regression: a bare "video/x-h264" capsfilter directly after fdsrc cannot
	// fixate caps onto fdsrc's untyped buffers and fails to preroll with
	// "Output caps are unfixed". typefind must classify the stream instead.
	if !strings.Contains(joined, "fdsrc fd=0 ! typefind ! h264parse") {
		t.Errorf("H264 pipeline must route fdsrc through typefind into h264parse, got: %v", args)
	}
	if strings.Contains(joined, "! video/x-h264 !") {
		t.Errorf("H264 pipeline must not use a bare video/x-h264 capsfilter after fdsrc, got: %v", args)
	}
}

func TestPlaybackPipelineArgs_VP8UsesMatroskademux(t *testing.T) {
	args := playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_VP8)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "fdsrc fd=0 ! matroskademux") {
		t.Errorf("VP8 pipeline must demux the WebM container via matroskademux, got: %v", args)
	}
	if !strings.Contains(joined, "! vp8dec !") {
		t.Errorf("VP8 pipeline must decode via vp8dec, got: %v", args)
	}
}

func TestPlaybackPipelineArgs_H264DecodesSingleThreaded(t *testing.T) {
	args := playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_H264)
	joined := strings.Join(args, " ")
	// Frame-based multithreading in avdec_h264 delays output by ~thread-count
	// frames; max-threads=1 removes that constant latency.
	if !strings.Contains(joined, "avdec_h264 max-threads=1") {
		t.Errorf("H264 pipeline must decode single-threaded to avoid frame-threading latency, got: %v", args)
	}
}

func TestPlaybackPipelineArgs_H264LeakyQueueBeforeDecoder(t *testing.T) {
	args := playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_H264)
	joined := strings.Join(args, " ")
	// A leaky queue between h264parse and the decoder drops whole access units
	// when decode falls behind, so an encoded-side backlog drains by dropping
	// rather than playing through.
	if !strings.Contains(joined, "h264parse ! queue max-size-buffers=2 leaky=downstream ! avdec_h264") {
		t.Errorf("H264 pipeline must have a leaky queue before the decoder, got: %v", args)
	}
}

func TestPlaybackPipelineArgs_VP8LeakyQueueBeforeDecoder(t *testing.T) {
	args := playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_VP8)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "matroskademux ! queue max-size-buffers=2 leaky=downstream ! vp8dec") {
		t.Errorf("VP8 pipeline must have a leaky queue before the decoder, got: %v", args)
	}
}

func TestPlayVideoWithGStreamer_MissingGStreamer(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // empty dir — no executables on PATH
	stubGSTFallback(t, nil)       // no install-location fallbacks either
	stubNonInteractive(t)         // no install prompt for the missing binary

	stream := &mockVideoStream{frames: []*agentpb.VideoFrame{{Data: []byte{0x00}, Codec: agentpb.VideoCodec_VIDEO_CODEC_H264}}}
	err := playVideoWithGStreamer(context.Background(), stream, true)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("expected 'not found' error, got: %v", err)
	}
}

func TestPlayVideoWithGStreamer_RemoteStreamErrorPrecedesMissingGStreamer(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // empty dir — no executables on PATH
	stubGSTFallback(t, nil)       // no install-location fallbacks either
	stubNonInteractive(t)         // no install prompt for the missing binary

	remoteErr := status.Error(codes.Unimplemented, "Camera streaming is currently not supported by Wendy Agent for Mac.")
	stream := &mockVideoStream{err: remoteErr}
	err := playVideoWithGStreamer(context.Background(), stream, true)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "Camera streaming is currently not supported by Wendy Agent for Mac.") {
		t.Fatalf("expected remote unsupported error, got: %v", err)
	}
	if strings.Contains(err.Error(), "not found") {
		t.Fatalf("remote unsupported error should not be masked by missing GStreamer: %v", err)
	}
}

type emptyCameraService struct {
	agentpb.UnimplementedWendyVideoServiceServer
}

func (emptyCameraService) ListVideoDevices(context.Context, *agentpb.ListVideoDevicesRequest) (*agentpb.ListVideoDevicesResponse, error) {
	return &agentpb.ListVideoDevicesResponse{}, nil
}

func TestCameraListPlaintextSwiftMacStillWorks(t *testing.T) {
	startUDSAgentWithFeatures(t, "darwin", []string{"native-process"}, func(s *grpc.Server) {
		agentpb.RegisterWendyVideoServiceServer(s, emptyCameraService{})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newCameraListCmd()
	cmd.SetContext(ctx)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("camera list on plaintext Wendy Agent for Mac: %v", err)
	}
}

func TestCameraListPlaintextWendyOSStillWorks(t *testing.T) {
	startUDSAgentWithOS(t, "linux", func(s *grpc.Server) {
		agentpb.RegisterWendyVideoServiceServer(s, emptyCameraService{})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newCameraListCmd()
	cmd.SetContext(ctx)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("camera list on plaintext WendyOS: %v", err)
	}
}

func TestCameraListPlaintextGoAgentOnDarwinStillWorks(t *testing.T) {
	startUDSAgentWithOS(t, "darwin", func(s *grpc.Server) {
		agentpb.RegisterWendyVideoServiceServer(s, emptyCameraService{})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newCameraListCmd()
	cmd.SetContext(ctx)
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("camera list on plaintext Go agent for Darwin: %v", err)
	}
}

func TestCameraTestOnSwiftMacExplainsUnsupportedOperation(t *testing.T) {
	startUDSAgentWithFeatures(t, "darwin", []string{"native-process"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newCameraTestCmd()
	cmd.SetContext(ctx)
	err := cmd.RunE(cmd, []string{"1"})
	if err == nil || !strings.Contains(err.Error(), "not supported") || strings.Contains(err.Error(), "wendy device enroll") {
		t.Fatalf("camera test error = %v, want unsupported network camera operation", err)
	}
}

type cameraCredentialService struct {
	agentpb.UnimplementedWendyVideoServiceServer
}

func (cameraCredentialService) SetCameraCredentials(_ context.Context, req *agentpb.SetCameraCredentialsRequest) (*agentpb.SetCameraCredentialsResponse, error) {
	if req.GetDeviceId() != 42 || req.GetPassword() != "test-password" {
		return nil, status.Error(codes.InvalidArgument, "wrong credentials or camera")
	}
	switch req.GetUsername() {
	case defaultCameraUser:
		return &agentpb.SetCameraCredentialsResponse{}, nil
	case "operator":
		return nil, status.Error(codes.PermissionDenied, "operator:test-password (test%2Dpassword)")
	default:
		return nil, status.Error(codes.InvalidArgument, "unexpected user")
	}
}

func (cameraCredentialService) ForgetCamera(_ context.Context, req *agentpb.ForgetCameraRequest) (*agentpb.ForgetCameraResponse, error) {
	if req.GetDeviceId() != 42 {
		return nil, status.Error(codes.NotFound, "unknown camera")
	}
	return &agentpb.ForgetCameraResponse{}, nil
}

// Exercise both command trees against a local agent socket. The Cloud mirror
// installs its normal command context without opening a live tunnel.
func TestCameraLoginAndForgetCompatibility(t *testing.T) {
	startUDSAgentWithOS(t, "linux", func(s *grpc.Server) {
		agentpb.RegisterWendyVideoServiceServer(s, cameraCredentialService{})
	})
	t.Setenv("WENDY_CAMERA_PASSWORD", "test-password")
	for _, mirror := range []bool{false, true} {
		for _, tc := range []struct{ command, user string }{
			{"login", ""}, {"login", "operator"}, {"forget", ""},
		} {
			t.Run(fmt.Sprintf("cloud=%t/%s/%s", mirror, tc.command, tc.user), func(t *testing.T) {
				factory := newDeviceCmd
				if mirror {
					factory = newCloudDeviceCmd
				}
				cmd, _, err := factory().Find([]string{"camera", tc.command})
				if err != nil || cmd == nil || cmd.Name() != tc.command || !cmd.Hidden {
					t.Fatal("missing hidden camera command")
				}
				if tc.user != "" {
					if err := cmd.Flags().Set("user", tc.user); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				cmd.SetContext(ctx)
				err = cmd.RunE(cmd, []string{"42"})
				if _, ok := cloudDeviceConfigFromContext(cmd.Context()); ok != mirror {
					t.Fatal("wrong command context")
				}
				if tc.user != "" {
					if err == nil || err.Error() != "saving camera login failed" || errors.Unwrap(err) != nil {
						t.Fatal("camera login must surface only the safe pairing failure")
					}
				} else if err != nil {
					t.Fatal("camera operation failed against local test agent")
				}
			})
		}
	}
}

func TestCameraLoginOnSwiftMacDoesNotPromptForUnsupportedOperation(t *testing.T) {
	startUDSAgentWithFeatures(t, "darwin", []string{"native-process"})
	t.Setenv("WENDY_CAMERA_PASSWORD", "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := newCameraLoginCmd()
	cmd.SetContext(ctx)
	err := cmd.RunE(cmd, []string{"1"})
	if err == nil || !strings.Contains(err.Error(), "not supported") || strings.Contains(err.Error(), "password") {
		t.Fatalf("camera login error = %v, want unsupported operation before password prompt", err)
	}
}

func TestCameraSwiftMacPreflightDefersToAgentEnrolledOrNot(t *testing.T) {
	startUDSAgentWithFeatures(t, "darwin", []string{"native-process"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := connectToAgent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The fake server is UDS; only simulate the transport marker here. No
	// production transport/authentication behavior is changed by this test.
	for _, mtls := range []bool{false, true} {
		conn.IsMTLS = mtls
		for _, action := range []cameraAction{cameraCapture, cameraV4L2Controls} {
			if err := cameraServicePreflight(ctx, conn, action); err != nil {
				t.Fatalf("Mac preflight (mTLS=%v, action=%d) must let the Agent answer: %v", mtls, action, err)
			}
		}
	}
}

func TestCameraPreflightCancellationDoesNotSuggestEnrollment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := cameraServicePreflight(ctx, &grpcclient.AgentConnection{}, cameraCapture)
	if !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("cancelled camera preflight = %v, want quiet user cancellation", err)
	}
}

func TestCameraViewUnsupportedSwiftOptionsDoNotSuggestEnrollment(t *testing.T) {
	startUDSAgentWithFeatures(t, "darwin", []string{"native-process"})
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"raw", []string{"--raw", "--stdout", "--id", "1", "--non-interactive"}, "H.264"},
		{"stable id", []string{"--stable-id", "usb-front", "--stdout", "--non-interactive"}, "Stable V4L2"},
		{"custom dimensions", []string{"--width", "640", "--id", "1", "--stdout", "--non-interactive"}, "Custom camera dimensions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := newCameraViewCmd()
			cmd.SetArgs(tc.args)
			err := cmd.ExecuteContext(ctx)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "wendy device enroll") {
				t.Fatalf("camera view error = %v, want %q without enrollment advice", err, tc.want)
			}
		})
	}
}

func firmwareMismatchError(t *testing.T) error {
	t.Helper()
	st := status.New(codes.FailedPrecondition, "firmware mismatch")
	with, err := st.WithDetails(&errdetails.ErrorInfo{Reason: streamreason.TegraFirmwareMismatch, Metadata: map[string]string{
		"rootfs_l4t": "R38.2.0", "boot_firmware_l4t": "R36.4.3",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return with.Err()
}

func TestCameraFirmwareDiagnostic(t *testing.T) {
	err := cameraStreamDiagnostic(firmwareMismatchError(t))
	for _, want := range []string{"R38.2.0", "R36.4.3", "wendy os install", "do not use --rootfs-only"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("diagnostic %q missing %q", err, want)
		}
	}
}

func TestCameraFirmwareDiagnosticOnFirstRecv(t *testing.T) {
	stream := &cameraDiagnosticStream{videoStream: &mockVideoStream{err: firmwareMismatchError(t)}}
	_, err := stream.Recv()
	if err == nil || !strings.Contains(err.Error(), "full USB recovery") {
		t.Fatalf("first Recv diagnostic = %v", err)
	}
}

func TestCameraViewPreservesRemotePipelineDiagnostic(t *testing.T) {
	message := "GStreamer pipeline failed for camera /dev/video0 using nvv4l2h264enc: exit status 1: ERROR: Could not initialize encoder"
	for _, stdout := range []bool{false, true} {
		stream := &cameraDiagnosticStream{videoStream: &mockVideoStream{err: status.Error(codes.Internal, message)}}
		var err error
		if stdout {
			err = pipeVideoToStdout(stream, io.Discard)
		} else {
			err = playVideoWithGStreamer(context.Background(), stream, false)
		}
		if err == nil || !strings.Contains(userFacingGRPCError(err), message) {
			t.Fatalf("stdout=%v: remote diagnostic was lost: %v", stdout, err)
		}
	}
}

// fakeCameraTester is a stub cameraTester: tests set resp or err directly
// rather than driving a real gRPC connection.
type fakeCameraTester struct {
	resp *agentpb.TestCameraCredentialsResponse
	err  error
}

func (f *fakeCameraTester) TestCameraCredentials(context.Context, *agentpb.TestCameraCredentialsRequest, ...grpc.CallOption) (*agentpb.TestCameraCredentialsResponse, error) {
	return f.resp, f.err
}

func TestRunCameraTest_OKOutput(t *testing.T) {
	client := &fakeCameraTester{resp: &agentpb.TestCameraCredentialsResponse{
		Result:  agentpb.TestCameraCredentialsResponse_RESULT_OK,
		Address: "10.98.0.50",
		Detail:  "camera 200 at 10.98.0.50 accepted the credentials",
	}}
	var buf bytes.Buffer
	if err := runCameraTest(context.Background(), client, 200, &buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "credentials accepted") {
		t.Fatalf("output = %q, want it to report accepted credentials", buf.String())
	}
}

func TestRunCameraTest_OKShowsDetail(t *testing.T) {
	client := &fakeCameraTester{resp: &agentpb.TestCameraCredentialsResponse{
		Result:  agentpb.TestCameraCredentialsResponse_RESULT_OK,
		Address: "10.98.0.50",
		Detail:  "camera 200 at 10.98.0.50 did not request authentication; the stream path returned RTSP 404 and may be wrong",
	}}
	var buf bytes.Buffer
	if err := runCameraTest(context.Background(), client, 200, &buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(buf.String(), "did not request authentication") {
		t.Fatalf("output = %q, want the probe's detail surfaced on success", buf.String())
	}
}

func TestRunCameraTest_OKNoDetailOmitsColon(t *testing.T) {
	client := &fakeCameraTester{resp: &agentpb.TestCameraCredentialsResponse{
		Result:  agentpb.TestCameraCredentialsResponse_RESULT_OK,
		Address: "10.98.0.50",
	}}
	var buf bytes.Buffer
	if err := runCameraTest(context.Background(), client, 200, &buf); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got, want := buf.String(), "Camera 200: credentials accepted (10.98.0.50).\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestRunCameraTest_AuthFailedNamesLoginFix(t *testing.T) {
	client := &fakeCameraTester{resp: &agentpb.TestCameraCredentialsResponse{
		Result:  agentpb.TestCameraCredentialsResponse_RESULT_AUTH_FAILED,
		Address: "10.98.0.50",
		Detail:  "camera 200 at 10.98.0.50 rejected the credentials (RTSP 401)",
	}}
	var buf bytes.Buffer
	err := runCameraTest(context.Background(), client, 200, &buf)
	if err == nil {
		t.Fatal("expected an error for rejected credentials")
	}
	if !strings.Contains(err.Error(), "wendy device camera login 200") {
		t.Fatalf("error = %v, want it to name the login fix", err)
	}
}

// The agent returns "no stored credentials" as a gRPC error (FailedPrecondition
// + ErrorInfo{IP_CAMERA_NO_CREDENTIALS}), the same as StreamVideo. runCameraTest
// must route it through the existing cameraStreamDiagnostic so it prints the
// established login hint with zero new mapping.
func TestRunCameraTest_NoCredentialsGetsLoginHint(t *testing.T) {
	st := status.New(codes.FailedPrecondition, "camera 200 has no stored credentials")
	with, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   "IP_CAMERA_NO_CREDENTIALS",
		Metadata: map[string]string{"device_id": "200"},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &fakeCameraTester{err: with.Err()}
	var buf bytes.Buffer
	testErr := runCameraTest(context.Background(), client, 200, &buf)
	if testErr == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(testErr.Error(), "wendy device camera login 200") {
		t.Fatalf("error = %v, want the established login hint", testErr)
	}
}

func TestRunCameraTest_UnreachableShowsDetail(t *testing.T) {
	client := &fakeCameraTester{resp: &agentpb.TestCameraCredentialsResponse{
		Result:  agentpb.TestCameraCredentialsResponse_RESULT_UNREACHABLE,
		Address: "10.98.0.50",
		Detail:  "camera 200 at 10.98.0.50 is unreachable",
	}}
	var buf bytes.Buffer
	err := runCameraTest(context.Background(), client, 200, &buf)
	if err == nil {
		t.Fatal("expected an error for an unreachable camera")
	}
	if !strings.Contains(err.Error(), "camera 200 at 10.98.0.50 is unreachable") {
		t.Fatalf("error = %v, want the probe's detail", err)
	}
}

// stubGSTFallback overrides the platform-specific fallback path list for the
// duration of the test.
func stubGSTFallback(t *testing.T, paths []string) {
	t.Helper()
	prev := gstLaunchFallbackPathsFn
	gstLaunchFallbackPathsFn = func() []string { return paths }
	t.Cleanup(func() { gstLaunchFallbackPathsFn = prev })
}

// stubNonInteractive forces isInteractiveTerminalFn to report a non-TTY
// session for the duration of the test, so tests exercising a missing
// gst-launch-1.0 never trigger the macOS install prompt.
func stubNonInteractive(t *testing.T) {
	t.Helper()
	prev := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return false }
	t.Cleanup(func() { isInteractiveTerminalFn = prev })
}

func TestEnsureGSTLaunch_FoundSkipsPrompt(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, gstLaunchName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing fake binary: %v", err)
	}
	stubGSTFallback(t, []string{bin})
	stubConfirmFn(t, func(string) bool {
		t.Fatal("must not prompt when gst-launch-1.0 is already resolvable")
		return false
	})

	got, err := ensureGSTLaunchForHostOS(context.Background(), "darwin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != bin {
		t.Errorf("got %q, want %q", got, bin)
	}
}

func TestEnsureGSTLaunch_NonDarwinSkipsPrompt(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubConfirmFn(t, func(string) bool {
		t.Fatal("must not prompt on a non-macOS host")
		return false
	})

	if _, err := ensureGSTLaunchForHostOS(context.Background(), "linux"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestEnsureGSTLaunch_NonInteractiveSkipsPrompt(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubNonInteractive(t)
	stubConfirmFn(t, func(string) bool {
		t.Fatal("must not prompt in a non-interactive session")
		return false
	})

	if _, err := ensureGSTLaunchForHostOS(context.Background(), "darwin"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestEnsureGSTLaunch_NoBrewSkipsPrompt(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubInteractive(t)
	stubBrewLookPath(t, func(string) (string, error) { return "", errors.New("brew not found") })
	stubConfirmFn(t, func(string) bool {
		t.Fatal("must not prompt when Homebrew is not installed")
		return false
	})

	if _, err := ensureGSTLaunchForHostOS(context.Background(), "darwin"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestEnsureGSTLaunch_DeclinedInstallReturnsNotFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubInteractive(t)
	stubBrewLookPath(t, func(string) (string, error) { return "/opt/homebrew/bin/brew", nil })
	stubConfirmFn(t, func(string) bool { return false })
	stubInstallGStreamer(t, func(context.Context) error {
		t.Fatal("must not install when the user declines")
		return nil
	})

	if _, err := ensureGSTLaunchForHostOS(context.Background(), "darwin"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 'not found' error, got: %v", err)
	}
}

func TestEnsureGSTLaunch_AcceptedInstallResolvesAfterwards(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	bin := filepath.Join(dir, gstLaunchName)
	stubGSTFallback(t, []string{bin})
	stubInteractive(t)
	stubBrewLookPath(t, func(string) (string, error) { return "/opt/homebrew/bin/brew", nil })
	stubConfirmFn(t, func(string) bool { return true })
	stubInstallGStreamer(t, func(context.Context) error {
		// Simulate a successful `brew install gstreamer` placing the binary.
		return os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755)
	})

	got, err := ensureGSTLaunchForHostOS(context.Background(), "darwin")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != bin {
		t.Errorf("got %q, want %q", got, bin)
	}
}

func TestEnsureGSTLaunch_InstallFailureIsWrapped(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubGSTFallback(t, nil)
	stubInteractive(t)
	stubBrewLookPath(t, func(string) (string, error) { return "/opt/homebrew/bin/brew", nil })
	stubConfirmFn(t, func(string) bool { return true })
	stubInstallGStreamer(t, func(context.Context) error { return errors.New("brew install failed") })

	_, err := ensureGSTLaunchForHostOS(context.Background(), "darwin")
	if err == nil || !strings.Contains(err.Error(), "installing GStreamer via Homebrew") {
		t.Fatalf("expected wrapped install error, got: %v", err)
	}
}

// stubInteractive forces isInteractiveTerminalFn to report an interactive TTY
// session for the duration of the test.
func stubInteractive(t *testing.T) {
	t.Helper()
	prev := isInteractiveTerminalFn
	isInteractiveTerminalFn = func() bool { return true }
	t.Cleanup(func() { isInteractiveTerminalFn = prev })
}

func stubConfirmFn(t *testing.T, fn func(string) bool) {
	t.Helper()
	prev := confirmFn
	confirmFn = fn
	t.Cleanup(func() { confirmFn = prev })
}

func stubBrewLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := brewLookPathFn
	brewLookPathFn = fn
	t.Cleanup(func() { brewLookPathFn = prev })
}

func stubInstallGStreamer(t *testing.T, fn func(context.Context) error) {
	t.Helper()
	prev := installGStreamerFn
	installGStreamerFn = fn
	t.Cleanup(func() { installGStreamerFn = prev })
}

func TestResolveGSTLaunch_FoundViaFallback(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // not on PATH

	dir := t.TempDir()
	bin := filepath.Join(dir, gstLaunchName)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing fake binary: %v", err)
	}
	stubGSTFallback(t, []string{filepath.Join(dir, "missing"), bin})

	got, err := resolveGSTLaunch()
	if err != nil {
		t.Fatalf("expected to resolve via fallback, got error: %v", err)
	}
	if got != bin {
		t.Errorf("got %q, want %q", got, bin)
	}
}

func TestResolveGSTLaunch_IgnoresDirectories(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	dir := t.TempDir()
	// A directory named like the binary must not be treated as a match.
	if err := os.Mkdir(filepath.Join(dir, gstLaunchName), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	stubGSTFallback(t, []string{filepath.Join(dir, gstLaunchName)})

	if _, err := resolveGSTLaunch(); err == nil {
		t.Fatal("expected error when only a directory matches, got nil")
	}
}

func TestLastKeyframeOffset_NoKeyframe(t *testing.T) {
	data := joinBytes(h264NAL(nalHdrP, 0xAA), h264NAL(nalHdrP, 0xBB))
	if off, ok := lastKeyframeOffset(data); ok {
		t.Errorf("expected no keyframe in a P-slice-only stream, got offset %d", off)
	}
}

func TestLastKeyframeOffset_SPSBeforeIDR(t *testing.T) {
	data := joinBytes(h264NAL(nalHdrSPS, 0x01), h264NAL(nalHdrPPS, 0x02), h264NAL(nalHdrIDR, 0x03))
	off, ok := lastKeyframeOffset(data)
	if !ok || off != 0 {
		t.Errorf("keyframe should start at the SPS (offset 0), got off=%d ok=%v", off, ok)
	}
}

func TestLastKeyframeOffset_PicksMostRecent(t *testing.T) {
	leading := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR), h264NAL(nalHdrP))
	data := joinBytes(leading, h264NAL(nalHdrSPS), h264NAL(nalHdrPPS), h264NAL(nalHdrIDR))
	off, ok := lastKeyframeOffset(data)
	if !ok || off != len(leading) {
		t.Errorf("expected the most recent keyframe at offset %d, got off=%d ok=%v", len(leading), off, ok)
	}
}

func TestLastKeyframeOffset_IDRWithoutSPS(t *testing.T) {
	leading := h264NAL(nalHdrP)
	data := joinBytes(leading, h264NAL(nalHdrIDR))
	off, ok := lastKeyframeOffset(data)
	if !ok || off != len(leading) {
		t.Errorf("a bare IDR should be reported at its own start code (offset %d), got off=%d ok=%v", len(leading), off, ok)
	}
}

func TestLastKeyframeOffset_ThreeByteStartCode(t *testing.T) {
	data := []byte{0x00, 0x00, 0x01, nalHdrSPS, 0x00, 0x00, 0x01, nalHdrIDR}
	off, ok := lastKeyframeOffset(data)
	if !ok || off != 0 {
		t.Errorf("expected keyframe at offset 0 with 3-byte start codes, got off=%d ok=%v", off, ok)
	}
}

func TestLastKeyframeOffset_Empty(t *testing.T) {
	if _, ok := lastKeyframeOffset(nil); ok {
		t.Error("expected no keyframe in empty data")
	}
}

func TestLastKeyframeOffset_MultiSliceKeyframe(t *testing.T) {
	// A keyframe picture is often coded as several IDR slices (e.g. x264enc
	// tune=zerolatency uses sliced threads). They are one access unit, which
	// begins at the SPS — not at the last slice.
	data := joinBytes(
		h264NAL(nalHdrSPS), h264NAL(nalHdrPPS),
		h264NAL(nalHdrIDR, 0x01), h264NAL(nalHdrIDR, 0x02), h264NAL(nalHdrIDR, 0x03),
	)
	off, ok := lastKeyframeOffset(data)
	if !ok || off != 0 {
		t.Errorf("multi-slice keyframe must start at the SPS (offset 0), got off=%d ok=%v", off, ok)
	}
}

func TestLastKeyframeOffset_PicksMostRecentMultiSlice(t *testing.T) {
	leading := joinBytes(
		h264NAL(nalHdrSPS), h264NAL(nalHdrPPS),
		h264NAL(nalHdrIDR, 0x01), h264NAL(nalHdrIDR, 0x02),
	)
	data := joinBytes(leading,
		h264NAL(nalHdrSPS), h264NAL(nalHdrPPS),
		h264NAL(nalHdrIDR, 0x03), h264NAL(nalHdrIDR, 0x04),
	)
	off, ok := lastKeyframeOffset(data)
	if !ok || off != len(leading) {
		t.Errorf("expected the second multi-slice keyframe at offset %d, got off=%d ok=%v", len(leading), off, ok)
	}
}

func TestLastKeyframeOffset_MultiSliceIDRWithoutSPS(t *testing.T) {
	// IDR slices with no SPS in this data: the keyframe begins at the first
	// slice, not the last.
	leading := h264NAL(nalHdrP, 0x09)
	data := joinBytes(leading, h264NAL(nalHdrIDR, 0x01), h264NAL(nalHdrIDR, 0x02))
	off, ok := lastKeyframeOffset(data)
	if !ok || off != len(leading) {
		t.Errorf("expected the keyframe at the first IDR slice (offset %d), got off=%d ok=%v", len(leading), off, ok)
	}
}

func TestH264FeedBuffer_RetainsSPSofMultiSliceKeyframes(t *testing.T) {
	feed := newH264FeedBuffer()
	keyframe := func(tag byte) []byte {
		return joinBytes(
			h264NAL(nalHdrSPS), h264NAL(nalHdrPPS),
			h264NAL(nalHdrIDR, tag, 0x01), h264NAL(nalHdrIDR, tag, 0x02),
		)
	}
	// Writer is behind: two multi-slice keyframes pile up before a take.
	feed.push(keyframe(0xA1))
	feed.push(keyframe(0xB2))

	data, _, _ := feed.take(context.Background())
	if len(data) < 5 || data[4]&0x1F != h264NalTypeSPS {
		t.Fatalf("taken bytes must start with an SPS, not a bare IDR slice")
	}
	if off, ok := lastKeyframeOffset(data); !ok || off != 0 {
		t.Errorf("taken bytes must begin at a keyframe, got off=%d ok=%v", off, ok)
	}
}

func TestH264FeedBuffer_PushTakeRoundTrips(t *testing.T) {
	feed := newH264FeedBuffer()
	idr := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR, 0x11))
	feed.push(idr)

	data, err, done := feed.take(context.Background())
	if err != nil || done {
		t.Fatalf("take: err=%v done=%v", err, done)
	}
	if !bytes.Equal(data, idr) {
		t.Errorf("take returned %v, want %v", data, idr)
	}
}

func TestH264FeedBuffer_DropsBacklogAheadOfKeyframe(t *testing.T) {
	feed := newH264FeedBuffer()
	idr1 := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR, 0x11))
	p1 := h264NAL(nalHdrP, 0x22)
	idr2 := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR, 0x33))
	p2 := h264NAL(nalHdrP, 0x44)

	// The writer never takes between pushes — gst-launch still starting up.
	feed.push(idr1)
	feed.push(p1)
	feed.push(idr2)
	feed.push(p2)

	data, _, _ := feed.take(context.Background())
	want := joinBytes(idr2, p2)
	if !bytes.Equal(data, want) {
		t.Errorf("take returned %v, want %v (backlog before the latest keyframe dropped)", data, want)
	}
}

func TestH264FeedBuffer_KeepsContiguousBytesWhenWriterKeepsUp(t *testing.T) {
	feed := newH264FeedBuffer()
	idr := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR))
	p1 := h264NAL(nalHdrP, 0x01)
	p2 := h264NAL(nalHdrP, 0x02)

	feed.push(idr)
	if d, _, _ := feed.take(context.Background()); !bytes.Equal(d, idr) {
		t.Fatalf("first take = %v, want %v", d, idr)
	}
	// P-frames with no newer keyframe must not be dropped when taken promptly.
	feed.push(p1)
	if d, _, _ := feed.take(context.Background()); !bytes.Equal(d, p1) {
		t.Errorf("take = %v, want %v", d, p1)
	}
	feed.push(p2)
	if d, _, _ := feed.take(context.Background()); !bytes.Equal(d, p2) {
		t.Errorf("take = %v, want %v", d, p2)
	}
}

func TestH264FeedBuffer_TakeDrainsBufferedBytesBeforeReportingEnd(t *testing.T) {
	feed := newH264FeedBuffer()
	idr := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR))
	feed.push(idr)
	feed.close(io.EOF)

	data, _, done := feed.take(context.Background())
	if done || !bytes.Equal(data, idr) {
		t.Fatalf("first take = %v done=%v, want the buffered bytes", data, done)
	}
	if _, _, done = feed.take(context.Background()); !done {
		t.Error("expected done on the second take")
	}
}

func TestH264FeedBuffer_TakePropagatesError(t *testing.T) {
	feed := newH264FeedBuffer()
	feed.close(errors.New("boom"))

	_, err, done := feed.take(context.Background())
	if !done || err == nil {
		t.Fatalf("expected a terminal error, got err=%v done=%v", err, done)
	}
}

func TestH264FeedBuffer_TakeUnblocksOnContextCancel(t *testing.T) {
	feed := newH264FeedBuffer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, done := feed.take(ctx); !done {
		t.Error("expected take to report done when the context is cancelled")
	}
}

func TestH264FeedBuffer_TakeBlocksUntilPush(t *testing.T) {
	feed := newH264FeedBuffer()
	idr := joinBytes(h264NAL(nalHdrSPS), h264NAL(nalHdrIDR))
	go feed.push(idr)

	data, err, done := feed.take(context.Background())
	if err != nil || done {
		t.Fatalf("take: err=%v done=%v", err, done)
	}
	if !bytes.Equal(data, idr) {
		t.Errorf("take = %v, want %v", data, idr)
	}
}

// producerRestartedError is the status the agent returns to a parameter-less
// viewer whose camera an episode capture took over.
func producerRestartedError(t *testing.T) error {
	t.Helper()
	return streamreason.New(codes.Unavailable,
		"video stream ended: episode capture restarted the camera producer at the campaign's requested parameters; reconnect to join the new stream",
		streamreason.CameraProducerRestarted, nil)
}

// Capture takeover ends a parameter-less viewer's stream on purpose: a new
// producer means a new sequence parameter set, and splicing both into one
// timeline would corrupt the decode. `camera view` is parameter-less by
// default, so it must rejoin rather than leave the operator with a dead
// window.
func TestCameraViewRejoinsAfterAProducerRestart(t *testing.T) {
	opens := 0
	open := func() (videoStream, error) {
		opens++
		if opens == 1 {
			return &mockVideoStream{err: producerRestartedError(t)}, nil
		}
		return &mockVideoStream{frames: []*agentpb.VideoFrame{{Data: []byte("frame")}}}, nil
	}
	var played [][]byte
	play := func(stream videoStream) error {
		for {
			frame, err := stream.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				// The real playback paths wrap the receive error; the rejoin
				// decision must see through that wrapping.
				return fmt.Errorf("receiving video: %w", err)
			}
			played = append(played, frame.GetData())
		}
	}

	if err := streamCameraRejoiningRestarts(context.Background(), open, play); err != nil {
		t.Fatalf("streamCameraRejoiningRestarts: %v", err)
	}
	if opens != 2 {
		t.Fatalf("streams opened = %d, want 2 (the original and the rejoin)", opens)
	}
	if len(played) != 1 || string(played[0]) != "frame" {
		t.Fatalf("frames played = %q, want the one frame from the replacement stream", played)
	}
}

// Any other error ends the viewer as before: only the restart is recoverable.
func TestCameraViewDoesNotRejoinOnOtherErrors(t *testing.T) {
	opens := 0
	open := func() (videoStream, error) {
		opens++
		return &mockVideoStream{err: status.Error(codes.Unavailable, "device gone")}, nil
	}
	play := func(stream videoStream) error {
		_, err := stream.Recv()
		return err
	}
	if err := streamCameraRejoiningRestarts(context.Background(), open, play); err == nil {
		t.Fatal("a plain Unavailable was swallowed")
	}
	if opens != 1 {
		t.Fatalf("streams opened = %d, want 1: only a producer restart is rejoined", opens)
	}
}

// A device that keeps restarting its producer keeps taking the camera over (a
// recording, or an app starting to share it). Say so rather than reconnecting
// forever, without claiming which.
func TestCameraViewGivesUpAfterRepeatedRestarts(t *testing.T) {
	opens := 0
	open := func() (videoStream, error) {
		opens++
		return &mockVideoStream{err: producerRestartedError(t)}, nil
	}
	play := func(stream videoStream) error {
		_, err := stream.Recv()
		return err
	}
	err := streamCameraRejoiningRestarts(context.Background(), open, play)
	if err == nil {
		t.Fatal("the viewer rejoined forever instead of reporting a busy device")
	}
	if !strings.Contains(err.Error(), "something on the device keeps taking the camera over (a recording, or an app starting to share it)") {
		t.Fatalf("error does not say the camera keeps being taken over: %v", err)
	}
	if strings.Contains(err.Error(), "busy recording") {
		t.Fatalf("error claims a recording is the cause: %v", err)
	}
	if opens != cameraRejoinAttempts {
		t.Fatalf("streams opened = %d, want %d", opens, cameraRejoinAttempts)
	}
}

func TestRenderCameraList_ShowsSharedApps(t *testing.T) {
	prev := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = prev })
	devices := []*agentpb.VideoDevice{
		{Id: 0, Name: "Logitech Brio 100", Path: "/dev/video0", Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_USB},
		{Id: 2, Name: "Other", Path: "/dev/video2", Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_USB},
	}
	shares := map[string]map[string]string{"/dev/video0": {
		"shared_with": "cv-a, cv-b",
		"share_state": "cv-a (reading), cv-b (idle)",
	}}
	var out bytes.Buffer
	if err := renderCameraList(&out, devices, false, shares); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "shared: cv-a (reading), cv-b (idle)") {
		t.Errorf("missing shared status:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "ready") {
		t.Errorf("unshared camera should stay ready:\n%s", out.String())
	}
}

func TestRenderCameraList_AgentWithoutShareKeysShowsReady(t *testing.T) {
	prev := jsonOutput
	jsonOutput = false
	t.Cleanup(func() { jsonOutput = prev })
	devices := []*agentpb.VideoDevice{
		{Id: 0, Name: "Logitech Brio 100", Path: "/dev/video0", Transport: agentpb.VideoTransport_VIDEO_TRANSPORT_USB},
	}
	// An older agent returns rows with no share keys; a failed call returns nil.
	for _, shares := range []map[string]map[string]string{
		nil,
		{"/dev/video0": {"transport": "usb"}},
	} {
		var out bytes.Buffer
		if err := renderCameraList(&out, devices, false, shares); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "shared:") || !strings.Contains(out.String(), "ready") {
			t.Errorf("want plain ready status:\n%s", out.String())
		}
	}
}

func TestCameraDiagnosticPreservesSDKCause(t *testing.T) {
	remote := streamreason.New(codes.Unauthenticated, "remote detail", streamreason.IPCameraNoCredentials, map[string]string{"device_id": "0"})
	err := fmt.Errorf("receiving video: %w", cameraStreamDiagnostic(remote))
	if !camera.NeedsCredentials(err) || CameraErrorReason(err) != streamreason.IPCameraNoCredentials || ExecutionErrorClass(err) != "other" {
		t.Fatalf("lost camera login identity or changed exit policy: %v", err)
	}
	if !strings.Contains(err.Error(), "camera login 0") || strings.Contains(err.Error(), "remote detail") {
		t.Fatalf("unexpected operator text: %v", err)
	}
	_, err = resolveCameraID(nil, 0, false, nil)
	if !errors.Is(err, camera.ErrNotFound) || CameraErrorReason(err) != "CAMERA_NOT_FOUND" {
		t.Fatal(err)
	}
	_, err = resolveCameraID([]*agentpb.VideoDevice{usbCam(0, "left"), usbCam(1, "right")}, 0, false, nil)
	if !errors.Is(err, camera.ErrAmbiguous) || CameraErrorReason(err) != "CAMERA_AMBIGUOUS" {
		t.Fatal(err)
	}
}
