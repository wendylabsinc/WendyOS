package commands

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/datagram"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb"
)

// fakePingSession answers every echo request immediately. It selects on ctx
// everywhere it can block so a cancelled test context always unblocks both
// sendEcho and recv, instead of leaking a goroutine parked on an idle channel
// past test end (see fakeDatagramSession in cloud_datagram_test.go and
// fakeAgentStream in go/internal/agent/services/datagram_relay_test.go for
// the same pattern).
type fakePingSession struct {
	ctx     context.Context
	mu      sync.Mutex
	replies chan *cloudpb.TunnelData
	drop    bool // when true, swallow requests (packet loss)
}

func newFakePingSession(ctx context.Context) *fakePingSession {
	return &fakePingSession{ctx: ctx, replies: make(chan *cloudpb.TunnelData, 16)}
}
func (f *fakePingSession) SendEcho(req *cloudpb.IcmpEchoRequest) error {
	f.mu.Lock()
	drop := f.drop
	f.mu.Unlock()
	if drop {
		return nil
	}
	reply := &cloudpb.TunnelData{IcmpReply: &cloudpb.IcmpEchoReply{
		Identifier:      req.GetIdentifier(),
		Sequence:        req.GetSequence(),
		Payload:         req.GetPayload(),
		OriginateUnixNs: req.GetOriginateUnixNs(),
		AgentUnixNs:     uint64(time.Now().UnixNano()),
	}}
	select {
	case f.replies <- reply:
		return nil
	case <-f.ctx.Done():
		return f.ctx.Err()
	}
}
func (f *fakePingSession) Recv() (*cloudpb.TunnelData, error) {
	select {
	case d, ok := <-f.replies:
		if !ok {
			return nil, io.EOF
		}
		return d, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

// failingPingSession never delivers a reply; its Recv() returns recvErr once
// a request has been sent, simulating a genuine transport failure
// (PermissionDenied, Unauthenticated, mesh-disabled, ...) rather than silence.
type failingPingSession struct {
	ctx     context.Context
	recvErr error
	sent    chan struct{}
	once    sync.Once
}

func newFailingPingSession(ctx context.Context, recvErr error) *failingPingSession {
	return &failingPingSession{ctx: ctx, recvErr: recvErr, sent: make(chan struct{})}
}
func (f *failingPingSession) SendEcho(*cloudpb.IcmpEchoRequest) error {
	f.once.Do(func() { close(f.sent) })
	return nil
}
func (f *failingPingSession) Recv() (*cloudpb.TunnelData, error) {
	select {
	case <-f.sent:
		return nil, f.recvErr
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func TestRunPingLoopCountsReplies(t *testing.T) {
	var out bytes.Buffer
	stats := datagram.Ping(context.Background(), newFakePingSession(t.Context()), "device-1", 3, time.Millisecond, &out)
	if stats.Sent != 3 || stats.Received != 3 {
		t.Fatalf("stats = %+v, want 3 sent / 3 received", stats)
	}
	if stats.Min <= 0 || stats.Max < stats.Min || stats.Avg < stats.Min {
		t.Fatalf("implausible RTTs: %+v", stats)
	}
	if got := strings.Count(out.String(), "seq="); got != 3 {
		t.Fatalf("printed %d replies, want 3:\n%s", got, out.String())
	}
}

// The response arrives while sendEcho still holds the loop. Time spent waiting
// to process that response must not be included in its network RTT.
type delayedReturnPingSession struct {
	*fakePingSession
	received chan struct{}
	once     sync.Once
}

func (s *delayedReturnPingSession) SendEcho(req *cloudpb.IcmpEchoRequest) error {
	if err := s.fakePingSession.SendEcho(req); err != nil {
		return err
	}
	select {
	case <-s.received:
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
	select {
	case <-time.After(300 * time.Millisecond):
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *delayedReturnPingSession) Recv() (*cloudpb.TunnelData, error) {
	reply, err := s.fakePingSession.Recv()
	if err == nil {
		s.once.Do(func() { close(s.received) })
	}
	return reply, err
}

func TestPingRTTExcludesReplyQueueDelay(t *testing.T) {
	session := &delayedReturnPingSession{fakePingSession: newFakePingSession(t.Context()), received: make(chan struct{})}
	stats := datagram.Ping(t.Context(), session, "device", 1, time.Second, io.Discard)
	if stats.Sent != 1 || stats.Received != 1 || stats.Err != nil {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if stats.Max >= 150*time.Millisecond {
		t.Fatalf("RTT includes time waiting to process an arrived reply: %v", stats.Max)
	}
}

// TestRunPingLoopCountsLoss exercises the real "no replies" exit path: a
// finite count against a session that swallows every echo must return on its
// own once the grace window after the last send elapses — no ctx cancel
// backstop involved. datagram.Ping is given context.Background() (never
// cancelled); only the safety net around the test itself has a deadline, and
// it fails the test (rather than silently making it pass) if the loop hangs.
func TestRunPingLoopCountsLoss(t *testing.T) {
	session := newFakePingSession(t.Context())
	session.drop = true
	var out bytes.Buffer

	statsCh := make(chan datagram.Stats, 1)
	go func() {
		statsCh <- datagram.Ping(context.Background(), session, "device-1", 2, 10*time.Millisecond, &out)
	}()

	select {
	case stats := <-statsCh:
		if stats.Sent != 2 || stats.Received != 0 {
			t.Fatalf("stats = %+v, want 2 sent / 0 received", stats)
		}
		if stats.Err != nil {
			t.Fatalf("stats.Err = %v, want nil (recv never errored, it just went silent)", stats.Err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("datagram.Ping did not return within 3s of the last send + grace window; the grace timer likely hung")
	}
}

// TestRunPingLoopSurfacesTransportError covers I6: a genuine transport error
// out of Recv() (PermissionDenied, Unauthenticated, mesh-disabled, ...) must
// be captured in stats.Err distinctly from silence, so callers can surface it
// instead of always printing the generic "may need a WendyOS update" hint.
func TestRunPingLoopSurfacesTransportError(t *testing.T) {
	wantErr := errors.New("permission denied: mesh is not enabled")
	session := newFailingPingSession(t.Context(), wantErr)
	var out bytes.Buffer

	statsCh := make(chan datagram.Stats, 1)
	go func() {
		statsCh <- datagram.Ping(context.Background(), session, "device-1", 1, 10*time.Millisecond, &out)
	}()

	select {
	case stats := <-statsCh:
		if stats.Sent != 1 || stats.Received != 0 {
			t.Fatalf("stats = %+v, want 1 sent / 0 received", stats)
		}
		if !errors.Is(stats.Err, wantErr) {
			t.Fatalf("stats.Err = %v, want %v", stats.Err, wantErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("datagram.Ping did not return within 3s")
	}
}

type sendErrorPing struct {
	*fakePingSession
	err error
}

func (s *sendErrorPing) SendEcho(*cloudpb.IcmpEchoRequest) error { return s.err }
func TestPingFirstRequestFailureIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	expected := errors.New("RPC unavailable")
	stats := datagram.Ping(ctx, &sendErrorPing{newFakePingSession(ctx), expected}, "device", 1, time.Millisecond, io.Discard)
	if !errors.Is(stats.Err, expected) || stats.Sent != 0 || stats.Received != 0 {
		t.Fatalf("first request failure lost: %+v", stats)
	}
}

// TestCloudPingFollowsWENDY_DEVICE covers I2: unlike its siblings `cloud
// tunnel` and `cloud run`, `cloud ping`'s RunE used to pass its local
// --device flag straight through without effectiveDeviceName's fallback, so
// WENDY_DEVICE was silently dropped and the interactive picker opened
// instead. cloudPingCommand itself reaches pickAuthEntry and
// pickCloudDiscoveryDevice, which need real config and network access, so
// this stubs cloudPingCommandFn — the lowest seam that still exercises the
// actual RunE closure's argument-building, which is exactly what the bug was
// in — rather than reaching further into cloud discovery machinery that has
// nothing to do with this regression.
func TestCloudPingFollowsWENDY_DEVICE(t *testing.T) {
	restoreDeviceGlobals(t)
	deviceFlag = ""
	t.Setenv(deviceEnvVar, "thor.local")
	applyDeviceEnv()

	orig := cloudPingCommandFn
	var gotDevice string
	cloudPingCommandFn = func(_ context.Context, _, device, _ string, _ int, _ time.Duration) error {
		gotDevice = device
		return nil
	}
	t.Cleanup(func() { cloudPingCommandFn = orig })

	cmd := newCloudPingCmd()
	cmd.SetContext(context.Background())
	if err := cmd.RunE(cmd, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if gotDevice != "thor.local" {
		t.Fatalf("cloud ping resolved device %q, want thor.local from WENDY_DEVICE", gotDevice)
	}
}
