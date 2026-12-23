//go:build linux

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshingress"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
)

// With the "local" network-access choice, host-exposed app ports stay on
// loopback whatever bind address the app asked for.
func TestLocalOnlyHostExposureListensOnLoopback(t *testing.T) {
	for _, protocol := range []string{"tcp", "udp"} {
		t.Run(protocol, func(t *testing.T) {
			backend, closeBackend := testHostPortEcho(t, protocol)
			defer closeBackend()
			for _, tt := range []struct{ bind, want string }{
				{"", "127.0.0.1"}, {"::", "127.0.0.1"}, {"0.0.0.0", "127.0.0.1"}, {"::1", "::1"},
			} {
				t.Run("bind="+tt.bind, func(t *testing.T) {
					port := reserveHostPort(t, protocol)
					manager := hostPorts{loopbackOnly: true}
					release, bind, err := manager.acquire(protocol, tt.bind, port, "127.0.0.1", backend)
					if err != nil {
						t.Fatal(err)
					}
					defer release()
					if bind != tt.want {
						t.Fatalf("listener bound %q, want %q", bind, tt.want)
					}
					assertHostPortEcho(t, protocol, tt.want, port, true)
				})
			}
		})
	}
}

func TestLocalOnlyManagerPassesLoopbackToApps(t *testing.T) {
	manager := newMeshCatalogManager(t.TempDir(), meshingress.NewRegistry(), zap.NewNop())
	manager.SetLocalOnly()
	backend, closeBackend := testHostPortEcho(t, "tcp")
	defer closeBackend()
	port := reserveHostPort(t, "tcp")
	mapping := appconfig.PortMapping{Host: port, Container: backend, Expose: []string{"host"}}
	if err := manager.StartMeshApp("app", "com.example.local", "127.0.0.1", "lo", "/proc/self/ns/net", "127.0.0.1",
		[]appconfig.PortMapping{mapping}, appconfig.ServiceDiscoveryPolicy{}); err != nil {
		t.Fatal(err)
	}
	defer manager.StopMeshApp("app")
	assertHostPortEcho(t, "tcp", "127.0.0.1", port, true)
	assertHostPortEcho(t, "tcp", "::1", port, false)
}

func TestLocalOnlySkipsHostDiscovery(t *testing.T) {
	for _, localOnly := range []bool{false, true} {
		var runs atomic.Int32
		previous := runHostBrowser
		runHostBrowser = func(ctx context.Context, _ *meshcatalog.LANBrowser) error {
			runs.Add(1)
			<-ctx.Done()
			return nil
		}
		manager := newMeshCatalogManager(t.TempDir(), meshingress.NewRegistry(), zap.NewNop())
		if localOnly {
			manager.SetLocalOnly()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		manager.RunHostDiscovery(ctx)
		cancel()
		runHostBrowser = previous
		if got := runs.Load() != 0; got == localOnly {
			t.Fatalf("local only %v: host browser ran = %v", localOnly, got)
		}
	}
}
