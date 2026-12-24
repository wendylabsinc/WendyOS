// Package viewer composes verified Cloud connections and independent H.264
// subscriptions. The caller owns login renewal, credential storage and UI.
package viewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/camera"
	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"github.com/wendylabsinc/wendy/go/thermal"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var ErrSignIn = deviceclient.ErrSignIn

type Device struct {
	apps     pb.WendyContainerServiceClient
	video    pb.WendyVideoServiceClient
	close    func()
	lifetime context.Context
	cancel   context.CancelFunc
	once     sync.Once
}

// Connect requires an exported login for tenant. The context bounds setup only.
// Renew credentials outside the viewer and reconnect if ErrSignIn is returned.
func Connect(ctx context.Context, login json.RawMessage, tenant, asset string) (*Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tenant == "" || asset == "" {
		return nil, fmt.Errorf("%w: tenant and asset required", deviceclient.ErrInvalid)
	}
	if len(login) == 0 {
		return nil, ErrSignIn
	}
	auth, err := deviceclient.ParseLogin(login, tenant)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", deviceclient.ErrInvalid, err)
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if account == nil || asset == "" {
		return nil, fmt.Errorf("%w: account and asset required", deviceclient.ErrInvalid)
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
	return &Device{apps: pb.NewWendyContainerServiceClient(conn), video: pb.NewWendyVideoServiceClient(conn), close: release, lifetime: ctx, cancel: cancel}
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

// Application describes one installed app, aggregated across its services.
type Application struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Running bool   `json:"running"`
}

// Apps uses the existing authenticated device connection.
func (d *Device) Apps(ctx context.Context) ([]Application, error) {
	ctx, done := d.scope(ctx)
	defer done()
	rows, err := containerops.List(ctx, d.apps)
	if err != nil {
		return nil, err
	}
	apps := make([]Application, 0, len(rows))
	for _, row := range rows {
		apps = append(apps, Application{ID: row.GetAppName(), Version: row.GetAppVersion(), Running: row.GetRunningState() == pb.AppRunningState_RUNNING})
	}
	return apps, nil
}

// StartApp waits for the agent to acknowledge startup.
func (d *Device) StartApp(ctx context.Context, id string) error {
	if id == "" {
		return deviceclient.ErrInvalid
	}
	ctx, done := d.scope(ctx)
	defer done()
	return containerops.Start(ctx, d.apps, id)
}

// StopApp asks the connected agent to stop an installed app.
func (d *Device) StopApp(ctx context.Context, id string) error {
	if id == "" {
		return deviceclient.ErrInvalid
	}
	ctx, done := d.scope(ctx)
	defer done()
	return containerops.Stop(ctx, d.apps, id)
}

type Camera struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (d *Device) list(ctx context.Context) ([]*pb.VideoDevice, error) {
	devices, err := camera.List(ctx, d.video, camera.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []*pb.VideoDevice
	for _, dev := range devices {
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
	return d.OpenContext(ctx, ctx, id)
}

// OpenContext bounds discovery and stream creation by setup and 20 seconds.
// After it returns, only lifetime, Device.Close or Stream.Close can cancel
// the subscription. The caller may immediately release the setup context.
func (d *Device) OpenContext(setup, lifetime context.Context, id string) (*Stream, error) {
	if err := setup.Err(); err != nil {
		return nil, err
	}
	setup, done := context.WithTimeout(setup, 20*time.Second)
	defer done()
	ctx, cancel := d.scope(lifetime)
	stop := context.AfterFunc(setup, cancel)
	sub, err := d.subscribe(ctx, id)
	// Detach before publishing the stream. If the timer already fired,
	// report the setup deadline instead of the derived cancellation.
	stop()
	if cause := setup.Err(); cause != nil {
		err = cause
	} else if cause := ctx.Err(); cause != nil {
		err = cause
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &Stream{sub: sub, ctx: ctx, cancel: cancel}, nil
}

func (d *Device) subscribe(ctx context.Context, id string) (camera.Stream, error) {
	list, err := d.list(ctx)
	if err != nil {
		return nil, err
	}
	dev, err := camera.Select(list, id)
	if err != nil {
		return nil, err
	}
	return camera.Open(ctx, d.video, &pb.StreamVideoRequest{StableId: dev.GetStableId(), DeviceId: dev.GetId(), Codec: pb.VideoCodec_VIDEO_CODEC_H264}, nil)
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
	case errors.Is(err, deviceclient.ErrStorage):
		return "storage"
	case errors.Is(err, deviceclient.ErrInvalid) || status.Code(err) == codes.InvalidArgument:
		return "invalid"
	case errors.Is(err, ErrSignIn):
		return "signIn"
	case errors.Is(err, camera.ErrAmbiguous) || errors.Is(err, deviceclient.ErrDeviceAmbiguous):
		return "ambiguous"
	case errors.Is(err, camera.ErrNotFound) || errors.Is(err, deviceclient.ErrDeviceMissing) || status.Code(err) == codes.NotFound:
		return "missing"
	}
	switch failure.Describe(err).Code {
	case failure.AuthenticationRequired, failure.CredentialsExpired:
		return "signIn"
	case failure.Cancelled:
		return "closed"
	case failure.NetworkUnavailable:
		return "disconnected"
	default:
		return "failed"
	}
}
