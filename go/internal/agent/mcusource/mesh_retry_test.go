package mcusource

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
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
	t.Run("persistent connection failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			lookups, dials := runMeshRetry(t, 110*time.Second, available)
			// One early attempt, the scheduled retry, then normal backoff.
			want := append(slices.Insert(slices.Clone(usual), 5, 43*time.Second), 87*time.Second)
			if !slices.Equal(lookups, want) || !slices.Equal(dials, []time.Duration{44 * time.Second, 57 * time.Second, 88 * time.Second}) {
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

// A usable route can precede the service listening on its signed port.
// Refusal of the early connection must not postpone the scheduled lookup.
func TestMeshRetryRecoversAfterRefusal(t *testing.T) {
	const original = "[fd45:b891:567f::5]:5054"
	for _, tc := range []struct {
		name                        string
		route, listening, earlyDial time.Duration
		target                      string
	}{
		{"near deadline", 54250 * time.Millisecond, 56500 * time.Millisecond, 56 * time.Second, original},
		{"port changed", 42750 * time.Millisecond, 45 * time.Second, 44 * time.Second, "[fd45:b891:567f::5]:5055"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				saved := browseContinuousFn
				defer func() { browseContinuousFn = saved }()
				browseContinuousFn = func(ctx context.Context, serviceType string) (<-chan discovery.MDNSService, error) {
					browse, _ := scriptedBrowse(t)
					return browse(ctx, serviceType)
				}
				p := SensorPairing{SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}
				client, camera := nativeVideoClient(), &selectionCamera{}
				var dials []time.Duration
				var targets []string
				var previous *wendycomTransport
				sup := NewSupervisor(zap.NewNop(), camera, func(pair SensorPairing, addr string) (SensorTransport, error) {
					if previous != nil && !previous.closed {
						t.Fatal("overlapping connection attempts")
					}
					dials = append(dials, time.Since(start))
					targets = append(targets, addr)
					previous = &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI, connect: func(context.Context) (wendycomClient, error) {
						if time.Since(start) < tc.listening {
							return nil, errors.New("connection refused")
						}
						return client, nil
					}}
					return previous, nil
				}, func(string) ros2camera.CameraWriter { return camera }, nil)
				sup.SetMeshSources(func() []models.LANDevice {
					if time.Since(start) < tc.route {
						return nil
					}
					port := 5054
					if tc.target != original && time.Since(start) >= tc.listening {
						port = 5055
					}
					return []models.LANDevice{{PrincipalURI: meshSourcePrincipal, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: port}}
				})
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()
				if err := sup.RunPairing(ctx, p, ""); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if !slices.Equal(dials, []time.Duration{tc.earlyDial, 57 * time.Second}) || !slices.Equal(targets, []string{original, tc.target}) || camera.frames != 1 {
					t.Fatalf("dials %v, targets %v, frames %d", dials, targets, camera.frames)
				}
				if client.closeCount() != 1 || client.listenerCount() != 0 {
					t.Fatal("retained connection after cancellation")
				}
			})
		})
	}
}
