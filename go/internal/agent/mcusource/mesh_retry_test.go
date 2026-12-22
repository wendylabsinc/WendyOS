package mcusource

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

// Use the boot-resume path with a silent LAN. Only the mDNS browse, mesh
// projection and transport factory are replaced.
func runMeshRetry(t *testing.T, stop time.Duration, sources func(time.Duration) []models.LANDevice) (lookups, dials []time.Duration) {
	t.Helper()
	start := time.Now()
	original := browseContinuousFn
	defer func() { browseContinuousFn = original }()
	browseContinuousFn = func(ctx context.Context, serviceType string) (<-chan discovery.MDNSService, error) {
		lookups = append(lookups, time.Since(start))
		browse, _ := scriptedBrowse(t)
		return browse(ctx, serviceType)
	}
	p := SensorPairing{SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}
	sup := NewSupervisor(zap.NewNop(), nil, func(pair SensorPairing, addr string) (SensorTransport, error) {
		if pair.SourcePrincipalURI != p.SourcePrincipalURI || addr != "[fd45:b891:567f::5]:5054" {
			t.Fatalf("unexpected dial: %s %s", pair.SourcePrincipalURI, addr)
		}
		dials = append(dials, time.Since(start))
		return nil, errors.New("connection failed")
	}, nil, nil)
	sup.SetMeshSources(func() []models.LANDevice { return sources(time.Since(start)) })
	ctx, cancel := context.WithTimeout(context.Background(), stop)
	defer cancel()
	if err := sup.RunPairing(ctx, p, ""); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != stop {
		t.Fatalf("stopped at %s with %v", time.Since(start), err)
	}
	t.Logf("lookups %v, dials %v", lookups, dials)
	return lookups, dials
}

func TestRunPairingMeshRetry(t *testing.T) {
	source := models.LANDevice{PrincipalURI: meshSourcePrincipal, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: 5054}
	// The fifth silent browse ends at 40s. The next one normally starts
	// at 56s, followed by a 30s backoff if it also fails.
	usual := []time.Duration{0, 6 * time.Second, 13 * time.Second, 22 * time.Second, 35 * time.Second, 56 * time.Second}
	const ready = 42*time.Second + 750*time.Millisecond
	available := func(elapsed time.Duration) []models.LANDevice {
		if elapsed < ready {
			return nil
		}
		return []models.LANDevice{source}
	}
	t.Run("route during backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lookups, dials := runMeshRetry(t, 60*time.Second, available)
			// Leave the LAN-first window intact. A failed connection must
			// still back off, even though its route stays available.
			if !slices.Equal(lookups, append(slices.Clone(usual[:5]), 43*time.Second)) || !slices.Equal(dials, []time.Duration{44 * time.Second}) {
				t.Fatalf("route ready at %s, lookups %v, dials %v", ready, lookups, dials)
			}
		})
	})
	t.Run("cancel during early lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lookups, dials := runMeshRetry(t, 43500*time.Millisecond, available)
			if !slices.Equal(lookups, append(slices.Clone(usual[:5]), 43*time.Second)) || len(dials) > 0 {
				t.Fatal("canceled lookup retained work")
			}
		})
	})
	t.Run("unusable or unrelated", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			invalid := []models.LANDevice{source, source, source, source, source, source}
			invalid[0].PrincipalURI += "-other"
			invalid[1].WendyLite = false
			invalid[2].IsMTLS = false
			invalid[3].Sensorlink = false
			invalid[4].Port = 65536
			invalid[5].IPAddress = ""
			var checks int
			lookups, dials := runMeshRetry(t, 90*time.Second, func(time.Duration) []models.LANDevice {
				checks++
				return invalid
			})
			if checks > 90 {
				t.Fatalf("too many mesh checks while unreachable: %d", checks)
			}
			if !slices.Equal(lookups, usual) || len(dials) != 0 {
				t.Fatalf("unusable mesh endpoints changed retries: lookups %v, dials %v", lookups, dials)
			}
		})
	})
	t.Run("route withdrawn during early lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lookups, dials := runMeshRetry(t, 60*time.Second, func(elapsed time.Duration) []models.LANDevice {
				if elapsed >= ready && (elapsed < 43500*time.Millisecond || elapsed >= 45*time.Second) {
					return []models.LANDevice{source}
				}
				return nil
			})
			// A route that vanished before dialing gets at most one early
			// lookup. Keep the original deadline despite further changes.
			if !slices.Equal(lookups, slices.Insert(slices.Clone(usual), 5, 43*time.Second)) || !slices.Equal(dials, []time.Duration{57 * time.Second}) {
				t.Fatalf("withdrawn route changed retries: lookups %v, dials %v", lookups, dials)
			}
		})
	})
	t.Run("route lost immediately before a scheduled retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			returned := false
			lookups, dials := runMeshRetry(t, 62*time.Second, func(elapsed time.Duration) []models.LANDevice {
				if elapsed == 55*time.Second && !returned {
					returned = true
					return []models.LANDevice{source}
				}
				return nil
			})
			// Even a route that disappears immediately after the check
			// cannot turn a one-second LAN preference into a full browse.
			if !slices.Equal(lookups, slices.Insert(slices.Clone(usual), 5, 55*time.Second)) || len(dials) != 0 {
				t.Fatal("early lookup delayed the scheduled retry")
			}
		})
	})
}
