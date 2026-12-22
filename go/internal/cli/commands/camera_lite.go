package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/wendylabsinc/wendy/go/camera"
	"io"
	"time"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/cli/providers"
	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	sensorlinkpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
	"github.com/wendylabsinc/wendy/go/sensorlink"
	"google.golang.org/protobuf/encoding/protojson"
)

type liteCameraClient = camera.LiteClient

var connectLiteCameraFn = func(target *SelectedDevice) (liteCameraClient, error) {
	p, ok := target.Provider.(*providers.MicroWendyProvider)
	if !ok {
		return nil, fmt.Errorf("selected device has no Wendy Lite provider")
	}
	return p.ConnectSensorLink(*target.External)
}

// The provider's dial does not take a context. Bound the caller's wait and
// close any connection that finishes after cancellation. Once connected,
// cancellation also interrupts pending WendyCom requests.
func openLiteCamera(ctx context.Context, target *SelectedDevice) (liteCameraClient, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	type result struct {
		client liteCameraClient
		err    error
	}
	connect := connectLiteCameraFn
	ready := make(chan result)
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	go func() {
		client, err := connect(target)
		select {
		case ready <- result{client, err}:
		case <-dialCtx.Done():
			if client != nil {
				client.Close()
			}
		}
	}()
	select {
	case <-dialCtx.Done():
		return nil, nil, dialCtx.Err()
	case r := <-ready:
		if r.err != nil {
			return nil, nil, r.err
		}
		stop := context.AfterFunc(ctx, func() { r.client.Close() })
		return r.client, func() {
			stop()
			r.client.Close()
		}, nil
	}
}

func liteVideoChannels(manifest *sensorlinkpb.SensorManifest) []*sensorlinkpb.SensorDescriptor {
	channels := make([]*sensorlinkpb.SensorDescriptor, 0)
	for _, channel := range manifest.GetSensors() {
		if channel.GetVideo() != nil {
			channels = append(channels, channel)
		}
	}
	return channels
}

func listLiteCameras(cmd *cobra.Command, target *SelectedDevice) error {
	client, closeClient, err := openLiteCamera(cmd.Context(), target)
	if err != nil {
		return err
	}
	defer closeClient()
	manifest, err := client.GetSensorManifest(3 * time.Second)
	if err != nil {
		return fmt.Errorf("listing SensorLink cameras: %w", err)
	}
	channels := liteVideoChannels(manifest)
	if jsonOutput {
		rows := make([]json.RawMessage, 0, len(channels))
		marshal := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}
		for _, ch := range channels {
			data, err := marshal.Marshal(ch)
			if err != nil {
				return err
			}
			rows = append(rows, data)
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(rows)
	}
	if len(channels) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No cameras found.")
		return nil
	}
	var rows [][]string
	for _, ch := range channels {
		v := ch.GetVideo()
		rows = append(rows, []string{
			fmt.Sprint(ch.GetChannelId()), ch.GetName(), v.GetCodec().String(),
			fmt.Sprintf("%dx%d", v.GetWidth(), v.GetHeight()), fmt.Sprint(v.GetFps()),
		})
	}
	fmt.Fprint(cmd.OutOrStdout(), tui.RenderTable([]string{"ID", "Name", "Codec", "Size", "FPS"}, rows))
	return nil
}

type liteCameraOptions struct {
	id                 uint32
	idSet              bool
	stableID           string
	width, height, fps uint32
	stdout, raw        bool
	nonInteractive     bool
}

func selectLiteCamera(manifest *sensorlinkpb.SensorManifest, opts liteCameraOptions, picker cameraPicker) (*sensorlinkpb.SensorDescriptor, error) {
	var candidates []*agentpb.VideoDevice
	channels := make(map[uint32]*sensorlinkpb.SensorDescriptor)
	var inputID uint32
	singleInput := true
	var preferred *sensorlinkpb.SensorDescriptor
	var preferredPixels uint64
	for _, ch := range liteVideoChannels(manifest) {
		v := ch.GetVideo()
		if opts.idSet && ch.GetChannelId() != opts.id {
			continue
		}
		if (opts.width != 0 && opts.width != v.GetWidth()) ||
			(opts.height != 0 && opts.height != v.GetHeight()) ||
			(opts.fps != 0 && opts.fps != v.GetFps()) {
			continue
		}
		if len(candidates) == 0 {
			inputID = ch.GetInputId()
		}
		singleInput = singleInput && ch.GetInputId() == inputID
		if v.GetCodec() == sensorlinkpb.VideoFormat_MJPEG || v.GetCodec() == sensorlinkpb.VideoFormat_H264 {
			pixels := uint64(v.GetWidth()) * uint64(v.GetHeight())
			if preferred == nil || pixels > preferredPixels ||
				(pixels == preferredPixels && ch.GetChannelId() < preferred.GetChannelId()) {
				preferred, preferredPixels = ch, pixels
			}
		}
		channels[ch.GetChannelId()] = ch
		candidates = append(candidates, &agentpb.VideoDevice{
			Id:   ch.GetChannelId(),
			Name: fmt.Sprintf("%s (%s %dx%d, %d fps)", ch.GetName(), v.GetCodec(), v.GetWidth(), v.GetHeight(), v.GetFps()),
			Path: fmt.Sprintf("SensorLink channel %d", ch.GetChannelId()),
		})
	}
	if len(candidates) == 0 && (opts.idSet || opts.width != 0 || opts.height != 0 || opts.fps != 0) {
		return nil, fmt.Errorf("no SensorLink video channel matches the requested ID or format; see `wendy device camera list`")
	}
	// Modes of one input are alternate formats of the same camera. Keep the
	// normal picker when the matching streams belong to multiple inputs.
	if !opts.idSet && singleInput && preferred != nil {
		return preferred, nil
	}
	id, err := resolveCameraID(candidates, opts.id, opts.idSet, picker)
	if err != nil {
		return nil, err
	}
	ch := channels[id]
	if ch == nil {
		return nil, fmt.Errorf("SensorLink video channel %d not found", id)
	}
	switch ch.GetVideo().GetCodec() {
	case sensorlinkpb.VideoFormat_MJPEG, sensorlinkpb.VideoFormat_H264:
		return ch, nil
	default:
		return nil, fmt.Errorf("SensorLink channel %d uses unsupported video codec %s", id, ch.GetVideo().GetCodec())
	}
}

// A serial write or Drain can remain blocked after Ctrl+C. Give graceful
// teardown time to unsubscribe and leave WendyCom mode, but do not keep the
// CLI alive indefinitely waiting for the USB device. The cleanup goroutine
// retains ownership of the connection until it finishes or the process exits.
func closeLiteCameraView(stream *camera.LiteStream, closeClient func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer closeClient()
		if stream != nil {
			stream.Close()
		}
	}()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		cliLogln("Camera connection cleanup timed out; exiting.")
	}
}

func viewLiteCamera(cmd *cobra.Command, target *SelectedDevice, opts liteCameraOptions) error {
	if opts.stableID != "" {
		return fmt.Errorf("Wendy Lite cameras use SensorLink channel IDs; use --id from `wendy device camera list` instead of --stable-id")
	}
	if opts.raw {
		return fmt.Errorf("Wendy Lite SensorLink cameras provide encoded video; --raw is unavailable")
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	client, closeClient, err := openLiteCamera(ctx, target)
	if err != nil {
		return err
	}
	var stream *camera.LiteStream
	defer func() { closeLiteCameraView(stream, closeClient) }()
	manifest, err := client.GetSensorManifest(3 * time.Second)
	if err != nil {
		return fmt.Errorf("listing SensorLink cameras: %w", err)
	}
	var picker cameraPicker
	if !opts.nonInteractive && isInteractiveTerminal() {
		picker = pickCamera
	}
	ch, err := selectLiteCamera(manifest, opts, picker)
	if err != nil {
		return err
	}
	stream, err = camera.OpenLite(ctx, client, ch)
	if err != nil {
		return err
	}
	codec := ch.GetVideo().GetCodec()
	cliLogln("Streaming SensorLink channel %d (%s, %dx%d, %d fps). Ctrl+C to stop.",
		ch.GetChannelId(), codec, ch.GetVideo().GetWidth(), ch.GetVideo().GetHeight(), ch.GetVideo().GetFps())
	if opts.stdout {
		err = writeLiteVideo(stream, cmd.OutOrStdout())
	} else {
		// Wait for a frame before launching a viewer, so connection failures
		// are reported even when GStreamer is not installed.
		var first *sensorlink.SensorFrame
		first, err = stream.Recv()
		if err == nil {
			err = playCameraPipeline(ctx, liteCameraPipeline(codec), !opts.nonInteractive, func(w io.Writer) error {
				if _, err := w.Write(first.Payload); err != nil {
					return err
				}
				return writeLiteVideo(stream, w)
			})
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func liteCameraPipeline(codec sensorlinkpb.VideoFormat_Codec) []string {
	if codec == sensorlinkpb.VideoFormat_H264 {
		return playbackPipelineArgs(agentpb.VideoCodec_VIDEO_CODEC_H264)
	}
	return []string{
		"fdsrc", "fd=0", "!", "jpegparse",
		"!", "queue", "max-size-buffers=2", "leaky=downstream",
		"!", "jpegdec", "!", "videoconvert",
		"!", "queue", "max-size-buffers=1", "leaky=downstream",
		"!", "autovideosink", "sync=false",
	}
}

func writeLiteVideo(s *camera.LiteStream, w io.Writer) error {
	for {
		f, err := s.Recv()
		if err != nil {
			return err
		}
		if _, err := w.Write(f.Payload); err != nil {
			return fmt.Errorf("writing SensorLink video: %w", err)
		}
	}
}
