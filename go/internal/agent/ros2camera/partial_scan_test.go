package ros2camera

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

func TestManagerRefreshKeepsOnlyExistingReadersForUnresolvedApps(t *testing.T) {
	for _, network := range []string{"host", "wired", "private"} {
		t.Run(network, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cameras.json")
			synctest.Test(t, func(t *testing.T) {
				graphs := []Graph{
					{Key: "live", InstanceKey: "old", DomainID: 7, NetworkNamespacePID: 107, HostNetwork: network != "private"},
					{Key: "leaving", InstanceKey: "leaving", DomainID: 9, NetworkNamespacePID: 109, HostNetwork: true},
				}
				m := NewManager(t.Context(), zap.NewNop(), &fakeLoopback{}, path, func(context.Context) ([]Graph, error) {
					return graphs, nil
				}, nil)
				defer m.Shutdown()
				var hostErr error
				m.hostInterfaces = func() ([]string, error) {
					if network == "wired" && hostErr == nil {
						return []string{"eth0"}, nil
					}
					return nil, hostErr
				}
				m.graphInterfaces = func(rtps.Config) ([]string, error) { return []string{"lo"}, nil }
				ep := rtps.Endpoint{Topic: "rt/front", Type: TypeImage, GUID: rtps.GUID{EntityID: 7}}
				leases := map[int]*fakeDiscoveryLease{}
				m.acquire = func(_ context.Context, cfg rtps.Config) (discoveryLease, error) {
					l := newFakeLease(cfg.Interface)
					if network == "wired" && (cfg.Interface != "eth0" || cfg.DomainID == 0) {
						return l, nil
					}
					l.endpoints = []rtps.Endpoint{ep}
					l.changed <- struct{}{}
					leases[cfg.DomainID] = l
					return l, nil
				}
				writer := &fakeWriter{}
				m.newWriter = func(string) cameraWriter { return writer }
				m.Start()
				synctest.Wait()
				var id uint32
				for _, cam := range m.List() {
					if cam.DomainID == 7 {
						id = cam.ID
					}
				}
				old := leases[7]
				sample := rtps.Sample{Writer: ep.GUID, Payload: floatImageSample(2, 2, 8, false, []float32{1, 2, 3, 4})}
				time.AfterFunc(time.Millisecond, func() { old.samples <- sample })
				_, release, err := m.Acquire(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				defer release()

				// An incomplete host scan must not forget who owns eth0 just
				// before the same container becomes unreadable.
				if network == "wired" {
					hostErr = errors.New("host interfaces unavailable")
					m.RequestRefresh()
					synctest.Wait()
					hostErr = nil
				}

				// One app starts, one stops and the live viewer's app cannot be read.
				next := Graph{Key: "new", InstanceKey: "new", DomainID: 8, NetworkNamespacePID: 108, HostNetwork: true}
				graphs = []Graph{{InstanceKey: "old", RetainOnly: true}, {InstanceKey: "unknown", RetainOnly: true}, next}
				for range 2 {
					m.RequestRefresh()
					synctest.Wait()
					if _, ok := m.Get(id); !ok || leases[7] != old || leases[8] == nil || len(leases) != 3 || len(m.List()) != 2 {
						t.Fatalf("after partial scan got %v, want the same live reader and the newcomer", m.List())
					}
					select {
					case <-leases[9].Done():
					default:
						t.Fatal("a confirmed stop kept its reader")
					}
				}
				time.Sleep(minFrameInterval)
				old.samples <- sample
				synctest.Wait()
				if writer.frames != 2 {
					t.Fatalf("viewer got %d frames, want a frame before and after the scan", writer.frames)
				}
				graphs = []Graph{next}
				m.RequestRefresh()
				synctest.Wait()
				if _, ok := m.Get(id); ok {
					t.Fatal("reader survived its own confirmed stop")
				}
			})
		})
	}
}
