// Package viewer composes verified Cloud connections and independent H.264
// subscriptions. The caller owns login renewal, credential storage and UI.
package viewer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/deviceclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/thermal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var ErrSignIn = deviceclient.ErrSignIn

type Device struct {
	video    pb.WendyVideoServiceClient
	close    func()
	lifetime context.Context
	cancel   context.CancelFunc
	once     sync.Once
}

// Connect requires an exported login for tenant. The context bounds setup only.
// Renew credentials outside the viewer and reconnect if ErrSignIn is returned.
func Connect(ctx context.Context, login json.RawMessage, tenant, asset string) (*Device, error) {
	if tenant == "" || asset == "" {
		return nil, errors.New("tenant and asset required")
	}
	if len(login) == 0 {
		return nil, ErrSignIn
	}
	auth, err := deviceclient.ParseLogin(login, tenant)
	if err != nil {
		return nil, err
	}
	if auth.Due(time.Now()) {
		return nil, ErrSignIn
	}
	client, err := auth.Client()
	if err != nil {
		return nil, err
	}
	return fromClient(ctx, client, asset)
}

// ConnectAccount refreshes a caller-owned account before opening a new
// connection. Close existing connections before switching accounts.
func ConnectAccount(ctx context.Context, account *deviceclient.Account, asset string) (*Device, error) {
	if account == nil || asset == "" {
		return nil, errors.New("account and asset required")
	}
	client, err := account.Client(ctx)
	if err != nil {
		return nil, err
	}
	return fromClient(ctx, client, asset)
}

func fromClient(ctx context.Context, client *deviceclient.Client, asset string) (*Device, error) {
	agent, err := client.Agent(ctx, asset)
	if err != nil {
		client.Close()
		return nil, err
	}
	return New(agent, func() { agent.Close(); client.Close() }), nil
}

// New wraps an existing agent connection. release is called once on Close.
func New(conn grpc.ClientConnInterface, release func()) *Device {
	ctx, cancel := context.WithCancel(context.Background())
	return &Device{video: pb.NewWendyVideoServiceClient(conn), close: release, lifetime: ctx, cancel: cancel}
}

// Close stops this viewer's operations even when the underlying connection is
// borrowed. Pass nil to New to leave the transport open.
func (d *Device) Close() {
	d.once.Do(func() {
		d.cancel()
		if d.close != nil {
			d.close()
		}
	})
}
func (d *Device) scope(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(d.lifetime, cancel)
	if d.lifetime.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

type Camera struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (d *Device) list(ctx context.Context) ([]*pb.VideoDevice, error) {
	resp, err := d.video.ListVideoDevices(ctx, &pb.ListVideoDevicesRequest{})
	if err != nil {
		return nil, err
	}
	var out []*pb.VideoDevice
	for _, dev := range resp.GetDevices() {
		if dev.GetStableId() != "" && thermal.CameraProfile(dev) == nil {
			out = append(out, dev)
		}
	}
	return out, nil
}
func (d *Device) Cameras(ctx context.Context) ([]Camera, error) {
	ctx, done := d.scope(ctx)
	defer done()
	list, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Camera, 0, len(list))
	for _, dev := range list {
		out = append(out, Camera{dev.GetStableId(), dev.GetName()})
	}
	return out, nil
}

type Stream struct {
	sub    camera.Stream
	ctx    context.Context
	read   sync.Mutex
	cancel context.CancelFunc
}

// Open resolves the stable ID again on each subscription. Empty selects only
// when exactly one eligible camera exists. ctx controls the subscription.
func (d *Device) Open(ctx context.Context, id string) (*Stream, error) {
	ctx, cancel := d.scope(ctx)
	setup, done := context.WithTimeout(ctx, 20*time.Second)
	defer done()
	list, err := d.list(setup)
	if err != nil {
		cancel()
		return nil, err
	}
	dev, err := camera.Select(list, id)
	if err != nil {
		cancel()
		return nil, err
	}
	sub, err := camera.Open(ctx, d.video, &pb.StreamVideoRequest{StableId: dev.GetStableId(), DeviceId: dev.GetId(), Codec: pb.VideoCodec_VIDEO_CODEC_H264}, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	return &Stream{sub: sub, ctx: ctx, cancel: cancel}, nil
}
func (s *Stream) Close() { s.cancel() }

// Next returns an Annex B chunk, which may span frame boundaries. Concurrent reads
// are serialized. Close can interrupt a blocked read.
func (s *Stream) Next() ([]byte, error) {
	s.read.Lock()
	defer s.read.Unlock()
	if e := s.ctx.Err(); e != nil {
		return nil, e
	}
	f, err := s.sub.Recv()
	if err != nil {
		s.Close()
		return nil, err
	}
	if f.GetCodec() != pb.VideoCodec_VIDEO_CODEC_H264 {
		s.Close()
		return nil, errors.New("expected H.264")
	}
	return f.GetData(), nil
}

// Failure provides the same actionable status to each platform.
func Failure(err error) string {
	switch {
	case err == nil:
		return ""
	case camera.IsProducerRestart(err):
		return "restart"
	case camera.NeedsCredentials(err):
		return "cameraCredentials"
	case errors.Is(err, ErrSignIn) || status.Code(err) == codes.Unauthenticated:
		return "signIn"
	case errors.Is(err, camera.ErrAmbiguous):
		return "ambiguous"
	case errors.Is(err, camera.ErrNotFound) || status.Code(err) == codes.NotFound:
		return "missing"
	case errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled:
		return "closed"
	case errors.Is(err, io.EOF), errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded || status.Code(err) == codes.Unavailable:
		return "disconnected"
	default:
		return "failed"
	}
}
