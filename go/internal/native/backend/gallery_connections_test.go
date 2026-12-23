package backend

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestGalleryConcurrentReadsShareDial(t *testing.T) {
	b := newTestBackend()
	defer b.galleryReset(true)
	var dials atomic.Int32
	started, proceed := make(chan struct{}), make(chan struct{})
	target := &grpcclient.AgentConnection{}
	b.connectTarget = func(context.Context, string) (*grpcclient.AgentConnection, liteConnection, error) {
		dials.Add(1)
		close(started)
		<-proceed
		return target, nil, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
			if err != nil {
				t.Error(err)
				return
			}
			if c != target {
				t.Error("different connection")
			}
			release(nil)
		}()
	}
	<-started
	close(proceed)
	wg.Wait()
	if dials.Load() != 1 {
		t.Fatalf("dialed %d times", dials.Load())
	}
	c, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
	if err != nil || c != target {
		t.Fatalf("reuse: %v", err)
	}
	release(nil)
	if dials.Load() != 1 {
		t.Fatal("sequential request redialed")
	}
}
func TestGalleryScopeResetCancelsDialAndBlocksReuse(t *testing.T) {
	b := newTestBackend()
	started := make(chan struct{})
	b.connectTarget = func(ctx context.Context, _ string) (*grpcclient.AgentConnection, liteConnection, error) {
		close(started)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
		done <- err
	}()
	<-started
	b.galleryReset(true)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("reset accepted stale dial")
		}
	case <-time.After(time.Second):
		t.Fatal("dial not cancelled")
	}
	if _, _, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"}); err == nil {
		t.Fatal("inactive pool allowed request")
	}
}
func TestGalleryFailureRedialsAndKeepsDevicesSeparate(t *testing.T) {
	b := newTestBackend()
	defer b.galleryReset(true)
	dials := 0
	b.connectTarget = func(context.Context, string) (*grpcclient.AgentConnection, liteConnection, error) {
		dials++
		return &grpcclient.AgentConnection{}, nil, nil
	}
	first, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
	if err != nil {
		t.Fatal(err)
	}
	release(errors.New("disconnected"))
	second, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	third, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "andrea"})
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	if first == second || second == third || dials != 3 {
		t.Fatal("failed connection or different device was reused")
	}
	b.galleryReset(true)
	b.gallery.mu.Lock()
	b.gallery.blocked = false
	b.gallery.mu.Unlock()
	fourth, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "ser9"})
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	if fourth == second || dials != 4 {
		t.Fatal("old account connection reused")
	}
}

func TestGalleryCapacityWaitsAndHonorsCancellation(t *testing.T) {
	b := newTestBackend()
	defer b.galleryReset(true)
	b.connectTarget = func(context.Context, string) (*grpcclient.AgentConnection, liteConnection, error) {
		return &grpcclient.AgentConnection{}, nil, nil
	}
	var releases []func(error)
	for _, key := range []string{"a", "b", "c", "d"} {
		_, r, e := b.galleryAcquire(context.Background(), GalleryTarget{Selector: key})
		if e != nil {
			t.Fatal(e)
		}
		releases = append(releases, r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, _, err := b.galleryAcquire(ctx, GalleryTarget{Selector: "e"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline, got %v", err)
	}
	releases[0](nil)
	_, release, err := b.galleryAcquire(context.Background(), GalleryTarget{Selector: "e"})
	if err != nil {
		t.Fatal(err)
	}
	release(nil)
	for _, r := range releases[1:] {
		r(nil)
	}
}

type galleryReuseFixture struct{ *visualFixtureClient }

func (c *galleryReuseFixture) Episodes(context.Context, *pb.DataEpisodesRequest, ...grpc.CallOption) (*pb.DataEpisodesResponse, error) {
	return &pb.DataEpisodesResponse{}, nil
}
func TestGalleryIndexPreviewPlaybackShareConnection(t *testing.T) {
	b := newTestBackend()
	defer b.galleryReset(true)
	dials := 0
	client := &galleryReuseFixture{&visualFixtureClient{manifest: data.Manifest{ID: "episode", State: "complete", CanonicalClock: "CLOCK_BOOTTIME", BootID: "boot"}}}
	b.connectTarget = func(context.Context, string) (*grpcclient.AgentConnection, liteConnection, error) {
		dials++
		return &grpcclient.AgentConnection{DataService: client}, nil, nil
	}
	if _, err := b.VisualEpisodesAt(GalleryTarget{Selector: "ser9"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VisualPreviewAt(GalleryTarget{Selector: "ser9"}, "episode"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.VisualEpisodeAt(GalleryTarget{Selector: "ser9"}, "episode"); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Fatalf("expected one dial across list, preview and playback, got %d", dials)
	}
}

func TestGallerySecureLANRejectsPlaintextEvenWithPooledConnection(t *testing.T) {
	t.Setenv("WENDY_CONFIG_DIR", t.TempDir())
	t.Setenv("WENDY_SECRET_STORE", "file")
	t.Setenv("WENDY_AGENT_SOCKET", "")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		calls.Add(1)
		return handler(ctx, req)
	}))
	pb.RegisterDataServiceServer(server, &recordingLibraryAgent{})
	go server.Serve(listener)
	defer server.Stop()
	b := newTestBackend()
	defer b.galleryReset(true)
	dial := b.connectTarget
	// Model an ordinary first-use dial that accepted a plaintext responder.
	// Keep the real secure route, with no saved account or preexisting pin.
	b.connectTarget = func(ctx context.Context, selector string) (*grpcclient.AgentConnection, liteConnection, error) {
		if secure, _ := ctx.Value(secureLANConnectionKey{}).(bool); secure {
			return dial(ctx, selector)
		}
		conn, err := grpc.NewClient(selector, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, nil, err
		}
		return grpcclient.NewFromConn(conn), nil, nil
	}
	target := GalleryTarget{Selector: listener.Addr().String(), RequiresMTLS: true}
	if _, err := b.VisualEpisodesAt(target); err == nil || calls.Load() != 0 {
		t.Fatal("first-use secure read reached plaintext responder")
	}
	if _, err := b.VisualEpisodesAt(GalleryTarget{Selector: target.Selector}); err != nil || calls.Load() != 1 {
		t.Fatalf("ordinary read did not populate pool: %v", err)
	}
	for name, read := range map[string]func() error{
		"index":    func() error { _, err := b.VisualEpisodesAt(target); return err },
		"preview":  func() error { _, err := b.VisualPreviewAt(target, "one"); return err },
		"playback": func() error { _, err := b.VisualEpisodeAt(target, "one"); return err },
		"summary":  func() error { _, err := b.VisualGalleryDataAt(target, "one", true); return err },
		"audio":    func() error { _, err := b.VisualGalleryDataAt(target, "one", false); return err },
		"metadata": func() error { _, err := b.GalleryMetadataFor(target, "one", false); return err },
		"media":    func() error { _, err := b.GalleryMetadataFor(target, "one", true); return err },
		"notification": func() error {
			_, err := b.NotificationVideoNear(target, "campaign", "dd97fd1c-db21-476f-b26f-b399d1fe229c", 0, "one")
			return err
		},
	} {
		if err := read(); err == nil || calls.Load() != 1 {
			t.Fatalf("%s reached plaintext responder or succeeded", name)
		}
	}
}
