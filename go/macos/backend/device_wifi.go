package backend

import (
	"context"
	"errors"
	"sync"
	"time"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Device Wi-Fi sheets own an independent connection, never the interactive
// device or its streams. The target cannot change during a settings session.
type deviceWiFiSessions struct {
	mu      sync.Mutex
	next    uint64
	blocked bool
	entries map[uint64]*deviceWiFiSession
}

type deviceWiFiSession struct {
	mu       sync.Mutex
	backend  *Backend
	selector string
	secure   bool
	ready    bool
	request  uint64
	ctx      context.Context
	cancel   context.CancelFunc
}

func (b *Backend) DeviceWiFiCreate(selector string, secure bool) uint64 {
	s := &b.deviceWiFi
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocked || selector == "" {
		return 0
	}
	if s.entries == nil {
		s.entries = make(map[uint64]*deviceWiFiSession)
	}
	child := New()
	child.connectTarget = b.connectTarget
	child.appTunnelContext = b.appTunnelContext
	ctx, cancel := context.WithCancel(context.Background())
	s.next++
	s.entries[s.next] = &deviceWiFiSession{backend: child, selector: selector, secure: secure, request: child.ReserveConnection(), ctx: ctx, cancel: cancel}
	return s.next
}

func (b *Backend) deviceWiFiSession(id uint64) *deviceWiFiSession {
	b.deviceWiFi.mu.Lock()
	defer b.deviceWiFi.mu.Unlock()
	return b.deviceWiFi.entries[id]
}

func (s *deviceWiFiSession) connect() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if _, err := s.backend.ConnectTargetRequest(s.selector, false, s.request, s.secure); err != nil {
		return err
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.backend.lite != nil || s.backend.conn == nil || !s.backend.conn.IsMTLS {
		_ = s.backend.Disconnect()
		return errors.New("Wi-Fi settings require an authenticated, provisioned WendyOS device")
	}
	return nil
}

func (b *Backend) DeviceWiFiRead(id uint64, scan bool) (NetworkSettings, error) {
	s := b.deviceWiFiSession(id)
	if s == nil {
		return NetworkSettings{}, errors.New("Wi-Fi settings are closed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return NetworkSettings{}, err
	}
	s.ready = false
	if s.backend.conn == nil {
		if err := s.connect(); err != nil {
			return NetworkSettings{}, err
		}
	}
	value, err := readDeviceWiFi(s.ctx, s.backend.conn.Conn, scan)
	// Only observations are retried. A Join response may be lost when the old
	// network disconnects, so it must never be replayed by connection recovery.
	if s.ctx.Err() == nil && (status.Code(err) == codes.Unavailable || status.Code(err) == codes.DeadlineExceeded) {
		if err = s.connect(); err == nil {
			value, err = readDeviceWiFi(s.ctx, s.backend.conn.Conn, scan)
		}
	}
	if s.ctx.Err() != nil {
		return NetworkSettings{}, s.ctx.Err()
	}
	s.ready = err == nil && value.WiFi != nil && value.WiFiError == ""
	return value, err
}

func readDeviceWiFi(ctx context.Context, conn grpc.ClientConnInterface, scan bool) (NetworkSettings, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := pb.NewWendyWiFiServiceClient(conn)
	var result NetworkSettings
	var statusErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		result.WiFi, statusErr = client.GetWiFiStatus(ctx, &pb.GetWiFiStatusRequest{})
		if statusErr == nil {
			result.WiFiError = result.WiFi.GetErrorMessage()
		}
	}()
	if scan {
		wg.Add(2)
		go func() {
			defer wg.Done()
			response, err := client.ListWiFiNetworks(ctx, &pb.ListWiFiNetworksRequest{})
			if err != nil {
				result.ScanError = err.Error()
			} else {
				result.Networks = response.GetNetworks()
			}
		}()
		go func() {
			defer wg.Done()
			response, err := client.ListKnownWiFiNetworks(ctx, &pb.ListKnownWiFiNetworksRequest{})
			if err != nil {
				result.KnownError = err.Error()
			} else {
				result.Known = response.GetNetworks()
			}
		}()
	}
	wg.Wait()
	return result, statusErr
}

func (b *Backend) DeviceWiFiJoin(id uint64, ssid, password string, security int32, hidden bool) (WiFiJoinOutcome, error) {
	s := b.deviceWiFiSession(id)
	if s == nil {
		return WiFiJoinNotSent, errors.New("Wi-Fi settings are closed")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return WiFiJoinNotSent, err
	}
	// Require a successful authenticated opening read. Never dial or retry a
	// write implicitly; reconnect through a read before the next explicit action.
	if !s.ready || s.backend.conn == nil || !s.backend.conn.IsMTLS {
		return WiFiJoinNotSent, errors.New("open the device's Wi-Fi settings before changing networks")
	}
	return joinAgentWiFi(s.ctx, s.backend.conn.Conn, ssid, password, security, hidden)
}

func (s *deviceWiFiSession) stop() {
	s.cancel()
	s.backend.ReserveConnection()
	s.backend.cancelOperation()
}

func (b *Backend) DeviceWiFiCancel(id uint64) {
	if s := b.deviceWiFiSession(id); s != nil {
		s.stop()
	}
}

func (b *Backend) DeviceWiFiClose(id uint64) {
	b.deviceWiFi.mu.Lock()
	s := b.deviceWiFi.entries[id]
	delete(b.deviceWiFi.entries, id)
	b.deviceWiFi.mu.Unlock()
	if s == nil {
		return
	}
	s.stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.backend.Disconnect()
}

func (b *Backend) deviceWiFiReset(blocked bool) {
	b.deviceWiFi.mu.Lock()
	b.deviceWiFi.blocked = blocked
	entries := b.deviceWiFi.entries
	b.deviceWiFi.entries = nil
	b.deviceWiFi.mu.Unlock()
	for _, s := range entries {
		s.stop()
	}
	for _, s := range entries {
		s.mu.Lock()
		_ = s.backend.Disconnect()
		s.mu.Unlock()
	}
}
