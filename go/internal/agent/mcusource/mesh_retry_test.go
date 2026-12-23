package mcusource

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/agent/sensorlink"
	"github.com/wendylabsinc/wendy/go/internal/cli/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	sensorpb "github.com/wendylabsinc/wendy/go/proto/gen/sensorlinkpb"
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

type retryCamera struct {
	selectionCamera
	first, last time.Time
	firstData   []byte
}

func (c *retryCamera) WriteFrame(frame ros2camera.Frame) error {
	c.last = time.Now()
	if c.first.IsZero() {
		c.first = c.last
		c.firstData = frame.Data
	}
	return c.selectionCamera.WriteFrame(frame)
}

func grayRetryJPEG(width, height int) []byte {
	return retryJPEG(image.NewGray(image.Rect(0, 0, width, height)))
}

func retryJPEG(img image.Image) []byte {
	var data bytes.Buffer
	if err := jpeg.Encode(&data, img, nil); err != nil {
		panic(err)
	}
	return data.Bytes()
}

var largeRetryJPEG = sync.OnceValue(func() []byte { return grayRetryJPEG(4097, 2160) })

// Keep the encoder's tables and make a flat progressive 4:4:4 picture.
// In the first DC scan a zero delta costs two zero bits per 8x8 block
// in each of the three planes. Verify the large fixture only once.
var overBudgetRetryJPEG = sync.OnceValues(func() ([]byte, error) {
	const width, height = 5120, 2880
	data := retryJPEG(image.NewRGBA(image.Rect(0, 0, 8, 8)))
	sof := bytes.Index(data, []byte{0xff, 0xc0})
	sos := bytes.Index(data, []byte{0xff, 0xda})
	if sof < 0 || sos < sof+19 || sos+14 > len(data) {
		return nil, errors.New("missing color JPEG headers")
	}
	data[sof+1], data[sof+11] = 0xc2, 0x11 // progressive, no luma subsampling
	binary.BigEndian.PutUint16(data[sof+5:], height)
	binary.BigEndian.PutUint16(data[sof+7:], width)
	data[sos+8], data[sos+10], data[sos+12] = 0x10, 0x10, 0 // DC only
	data = append(data[:sos+14], make([]byte, width*height/64*3*2/8)...)
	data = append(data, 0xff, 0xd9)
	_, err := jpeg.Decode(bytes.NewReader(data))
	return data, err
})

// Waiting for a large decoder must not hold up a different camera or outlive
// the pairing. No actual large allocation is required to exercise the wait.
func TestLargeJPEGDecodeCancellation(t *testing.T) {
	picture := largeRetryJPEG()
	synctest.Test(t, func(t *testing.T) {
		if !largeJPEGDecodes.TryAcquire(largeJPEGBufferBytes) {
			t.Fatal("decode capacity already in use")
		}
		defer largeJPEGDecodes.Release(largeJPEGBufferBytes)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan bool, 1)
		go func() {
			usable, _ := usableFirstJPEG(ctx, picture, true)
			done <- usable
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("large picture did not wait for capacity")
		default:
		}
		if ok, _ := usableFirstJPEG(ctx, nativeVideoPicture(), true); !ok {
			t.Fatal("small camera blocked by large camera")
		}
		cancel()
		if <-done {
			t.Fatal("canceled picture marked usable")
		}
	})
}

type retrySensor struct {
	first    time.Time
	readings []byte
	released int
}

func (s *retrySensor) Mount(_ SensorPairing, ds []*sensorpb.SensorDescriptor) ([]uint32, func(*sensorlink.SensorFrame) bool, func()) {
	return []uint32{ds[0].ChannelId}, func(f *sensorlink.SensorFrame) bool {
		if s.first.IsZero() {
			s.first = time.Now()
		}
		s.readings = append(s.readings, f.Payload...)
		return true
	}, func() { s.released++ }
}

// A sequential 4:2:0 JPEG can transmit each component separately.
// A zero-delta Y block followed by EOB takes six bits (001010).
// Each chroma block takes four zero bits. Keep the end marker even
// when the last scan is lost, which a full decoder can silently accept.
func separateScanRetryJPEG(t *testing.T) (complete, missingCr []byte) {
	t.Helper()
	const width, height = 5120, 2880
	header, _, ok := bytes.Cut(retryJPEG(image.NewRGBA(image.Rect(0, 0, 8, 8))), []byte{0xff, 0xda})
	sof := bytes.Index(header, []byte{0xff, 0xc0})
	if !ok || sof < 0 {
		t.Fatal("missing JPEG header")
	}
	binary.BigEndian.PutUint16(header[sof+5:], height)
	binary.BigEndian.PutUint16(header[sof+7:], width)
	frame := append(header, 0xff, 0xda, 0, 8, 1, 1, 0, 0, 63, 0)
	frame = append(frame, bytes.Repeat([]byte{0x28, 0xa2, 0x8a}, width*height/64/4)...)
	for _, id := range []byte{2, 3} {
		frame = append(frame, 0xff, 0xda, 0, 8, 1, id, 0x11, 0, 63, 0)
		frame = append(frame, make([]byte, width*height/64/4/2)...)
		if id == 2 {
			missingCr = append(bytes.Clone(frame), 0xff, 0xd9)
		}
	}
	return append(frame, 0xff, 0xd9), missingCr
}

// The route appears at 42.75s. The early dial starts at 44s and ordinary
// discovery would dial at 57s. Charge every connection the full setup time.
func TestMeshRetrySlowStart(t *testing.T) {
	color := retryJPEG(image.NewYCbCr(image.Rect(0, 0, 4000, 3000), image.YCbCrSubsampleRatio420))
	wide := grayRetryJPEG(4096, 2304)
	progressive, err := overBudgetRetryJPEG()
	if err != nil {
		t.Fatal(err)
	}
	cut := func(picture []byte, at int) []byte {
		return append(bytes.Clone(picture[:at]), 0xff, 0xd9)
	}
	// Leave the end marker intact, losing only the last 11 bytes of the scan.
	cut5K := cut(progressive, len(progressive)-2-11)
	separate, missingCr := separateScanRetryJPEG(t)
	// The native feed needs DecodeConfig. Conditioning tables between
	// scans are harmless, but before SOF they hide the dimensions from it.
	unreadable := slices.Concat(separate[:2], []byte{0xff, 0xcc, 0, 6, 0, 0x10, 0x10, 5}, separate[2:])
	if _, err := jpeg.DecodeConfig(bytes.NewReader(unreadable)); err == nil {
		t.Fatal("expected a header the native feed cannot read")
	}
	// A damaged JFIF marker can look like an unsupported frame header.
	// All of the original scans and the end marker are still intact.
	badHeader := slices.Concat(progressive[:2], []byte{0xff, 0xc3, 0, 16, 'J', 'F', 'I', 'F', 0, 1, 1, 0, 0, 1, 0, 1, 0, 0}, progressive[2:])
	retry := []time.Duration{44 * time.Second, 93 * time.Second}
	const ordinary = 57*time.Second + 33*time.Second
	for _, tc := range []struct {
		name                  string
		picture, damaged      []byte
		understated, periodic bool
		transient, repeat     bool
		setup, by, stop       time.Duration
		wantDials             []time.Duration
	}{
		{name: "periodic sensor", periodic: true, setup: 23 * time.Second, by: 67 * time.Second},
		{name: "small camera", picture: nativeVideoPicture(), setup: 33 * time.Second, by: 77 * time.Second},
		{name: "4097x2160", picture: largeRetryJPEG(), setup: 33 * time.Second, by: ordinary},
		{name: "4097x2160 understated", picture: largeRetryJPEG(), understated: true, setup: 33 * time.Second, by: ordinary},
		{name: "4096x2304", picture: wide, setup: 33 * time.Second, by: ordinary},
		{name: "4096x2304 understated with sensor", picture: wide, understated: true, periodic: true, setup: 33 * time.Second, by: ordinary},
		{name: "4000x3000 color with sensor", picture: color, periodic: true, setup: 33 * time.Second, by: ordinary},
		{name: "4000x3000 color understated", picture: color, understated: true, setup: 33 * time.Second, by: ordinary},
		{name: "4000x3000 good frame after a cut scan", picture: color, damaged: cut(color, len(color)/2), transient: true, setup: 33 * time.Second, by: ordinary + time.Second},
		{name: "4000x3000 cut scan then silence", picture: color, damaged: cut(color, len(color)/2), setup: 33 * time.Second, by: 126 * time.Second},
		{name: "4096x2304 understated cut scan then silence", picture: wide, understated: true, damaged: cut(wide, len(wide)/2), setup: 33 * time.Second, by: 126 * time.Second},
		{name: "5K unreadable dimensions", picture: separate, damaged: unreadable, setup: 33 * time.Second, by: 126 * time.Second, wantDials: retry},
		{name: "5K repeated corrupt headers", picture: progressive, damaged: badHeader, repeat: true, setup: 33 * time.Second, by: 126 * time.Second, wantDials: retry},
		{name: "5K missing final color scan", picture: separate, damaged: missingCr, setup: 33 * time.Second, by: 126 * time.Second, wantDials: retry},
		{name: "5K repeated cut scans", picture: progressive, damaged: cut5K, repeat: true, setup: 33 * time.Second, by: 126 * time.Second, wantDials: retry},
		{name: "5K understated repeated cut scans", picture: progressive, damaged: cut5K, repeat: true, understated: true,
			setup: 33 * time.Second, by: 126 * time.Second, wantDials: retry},
		// Stop after four good frames, before the quiet camera could time out.
		{name: "5K good frame after a cut scan", picture: progressive, damaged: cut5K, transient: true,
			setup: 33 * time.Second, by: 78 * time.Second, stop: 82 * time.Second, wantDials: []time.Duration{44 * time.Second}},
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
				camera, sensor := &retryCamera{}, &retrySensor{}
				stop := tc.stop
				if stop == 0 {
					stop = 130 * time.Second
				}
				var clients []*fakeWendycomClient
				var dials []time.Duration
				sup := NewSupervisor(zap.NewNop(), camera, func(pair SensorPairing, addr string) (SensorTransport, error) {
					if n := len(clients); n > 0 && clients[n-1].closeCount() != 1 {
						t.Fatal("overlapping sessions")
					}
					dial := time.Since(start)
					dials = append(dials, dial)
					client := nativeVideoClient()
					if tc.picture == nil {
						client.manifest.Sensors = nil
					} else {
						cfg, err := jpeg.DecodeConfig(bytes.NewReader(tc.picture))
						if err != nil {
							t.Fatal(err)
						}
						v := client.manifest.Sensors[0].GetVideo()
						v.Width, v.Height, v.Fps = uint32(cfg.Width), uint32(cfg.Height), 1
						if tc.understated {
							v.Width, v.Height = 3840, 2160
						}
					}
					if tc.periodic {
						ch := genericDescriptors(3)[0]
						ch.InputId, ch.GetSensor().RateHz = 3, 10
						client.manifest.Sensors = append(client.manifest.Sensors, ch)
					}
					client.onSubscribe = func() {
						if tc.damaged != nil && (tc.transient || dial < 57*time.Second) {
							frame := wholeFrame(1, 1)
							frame.Payload = tc.damaged
							client.send(frame)
							if tc.repeat {
								for delay := time.Second; dial+tc.setup+delay < stop; delay += time.Second {
									next := wholeFrame(1, uint32(delay/time.Second)+1)
									next.Payload = tc.damaged
									time.AfterFunc(delay, func() { client.send(next) })
								}
							}
							if !tc.transient {
								return
							}
						}
						for _, id := range client.subscribed[0] {
							if id == 3 {
								for i, value := range []byte{71, 72, 73} {
									frame := wholeFrame(id, uint32(i+1))
									frame.Payload = []byte{value}
									client.send(frame)
								}
								continue
							}
							for i := range 4 {
								frame := wholeFrame(id, uint32(i+1))
								frame.Payload = tc.picture
								delay := time.Duration(i) * time.Second
								if tc.transient {
									frame.FrameSeq++
									delay += time.Second
								}
								time.AfterFunc(delay, func() { client.send(frame) })
							}
						}
					}
					return &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI,
						connect: func(ctx context.Context) (wendycomClient, error) {
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-time.After(tc.setup):
								clients = append(clients, client)
								return client, nil
							}
						}}, nil
				}, func(string) ros2camera.CameraWriter { return camera }, nil)
				sup.SetGenericSink(sensor)
				sup.SetMeshSources(func() []models.LANDevice {
					if time.Since(start) < 42750*time.Millisecond {
						return nil
					}
					return []models.LANDevice{{PrincipalURI: p.SourcePrincipalURI, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: 5054}}
				})
				ctx, cancel := context.WithTimeout(context.Background(), stop)
				defer cancel()
				if err := sup.RunPairing(ctx, p, ""); !errors.Is(err, context.DeadlineExceeded) || sup.IsPairingConnected(p) {
					t.Fatalf("pairing did not stop cleanly: %v", err)
				}
				for _, c := range clients {
					if c.closeCount() != 1 || c.listenerCount() != 0 || !slices.EqualFunc(c.subscribed, c.unsubscribes(), slices.Equal) {
						t.Fatal("subscription not cleaned up")
					}
				}
				if tc.periodic {
					first := sensor.first.Sub(start)
					t.Logf("dials %v, first reading %v, samples %v", dials, first, sensor.readings)
					if sensor.first.IsZero() || first > tc.by || !bytes.Equal(sensor.readings, []byte{71, 72, 73}) || sensor.released != 1 {
						t.Errorf("expected three intact readings starting by %v and one release, got %d releases", tc.by, sensor.released)
					}
				}
				if tc.picture != nil {
					first := camera.first.Sub(start)
					_, err := jpeg.Decode(bytes.NewReader(camera.firstData))
					t.Logf("dials %v, first picture %v, frames %d", dials, first, camera.frames)
					if tc.wantDials != nil && (!slices.Equal(dials, tc.wantDials) || first != tc.by) {
						t.Errorf("want dials %v and first intact picture at %v", tc.wantDials, tc.by)
					}
					if camera.first.IsZero() || first > tc.by || camera.frames != 4 || !bytes.Equal(camera.firstData, tc.picture) || err != nil {
						t.Errorf("expected four intact pictures starting by %v, first decode error %v", tc.by, err)
					}
				}
			})
		})
	}
}

// Subscribe can succeed before a recovering board is ready to send samples.
// Only the speculative session gets the original scheduled retry.
func TestMeshRetrySilentSubscription(t *testing.T) {
	early := []time.Duration{44 * time.Second}
	retried := []time.Duration{44 * time.Second, 57 * time.Second}
	picture := liteCameraJPEG(t, 1)
	truncated := picture[:len(picture)-2]
	scanWithoutHeader := []byte{0xff, 0xd8, 0xff, 0xda, 0, 2, 1, 0xff, 0xd9}
	dht := bytes.Index(picture, []byte{0xff, 0xc4})
	sos := bytes.Index(picture, []byte{0xff, 0xda})
	if dht < 0 || sos <= dht {
		t.Fatal("expected a Huffman table followed by a scan")
	}
	abbreviated := append(bytes.Clone(picture[:dht]), picture[sos:]...)
	scanStart := func(data []byte) int {
		i := bytes.Index(data, []byte{0xff, 0xda}) + 2
		return i + int(binary.BigEndian.Uint16(data[i:]))
	}
	cutScan := func(n int) []byte {
		return append(bytes.Clone(picture[:scanStart(picture)+n]), 0xff, 0xd9)
	}
	halfScan := func(data []byte) []byte {
		start := scanStart(data)
		return append(bytes.Clone(data[:start+(len(data)-2-start)/2]), 0xff, 0xd9)
	}
	wide, portrait, large := grayRetryJPEG(4097, 48), grayRetryJPEG(48, 4097), largeRetryJPEG()
	if _, err := jpeg.DecodeConfig(bytes.NewReader(truncated)); err != nil {
		t.Fatal("expected a readable header on the incomplete frame", err)
	}
	for _, tc := range []struct {
		name                 string
		generic, mixed       bool
		periodicSibling      bool
		declaredWidth        uint32 // nonzero selects a 2160-line camera mode
		alternateMode        bool
		manifestOnly, pinned bool
		rate                 uint32
		setup, sampleDelay   time.Duration
		retrySetup           time.Duration
		change, stop         time.Duration
		loseRoute            bool
		firstPicture         []byte // unconfirmed initial picture on the early subscription
		crossing             bool   // offer the first picture just before and after the scheduled lookup ends
		validPicture         []byte
		sendOn               int // session that supplies a sample, or zero for none
		want                 []time.Duration
	}{
		{name: "silent camera", sendOn: 2, want: retried},
		{name: "truncated header then silence", firstPicture: picture[:12], sendOn: 2, want: retried},
		{name: "complete scan without image dimensions", firstPicture: scanWithoutHeader, sendOn: 2, want: retried},
		{name: "truncated scan then silence", firstPicture: truncated, sendOn: 2, want: retried},
		{name: "empty scan before end marker", firstPicture: cutScan(0), sendOn: 2, want: retried},
		{name: "one scan byte before end marker", firstPicture: cutScan(1), sendOn: 2, want: retried},
		{name: "half scan before end marker", firstPicture: halfScan(picture), sendOn: 2, want: retried},
		{name: "abbreviated MJPEG", validPicture: abbreviated, sendOn: 1, want: early},
		{name: "padded MJPEG", validPicture: append(bytes.Clone(picture), 0, 0, 0), sendOn: 1, want: early},
		{name: "wide MJPEG", validPicture: wide, sendOn: 1, want: early},
		{name: "wide half scan then silence", firstPicture: halfScan(wide), sendOn: 2, want: retried},
		{name: "portrait MJPEG", validPicture: portrait, sendOn: 1, want: early},
		{name: "portrait half scan then silence", firstPicture: halfScan(portrait), sendOn: 2, want: retried},
		// In the ordinary path the first picture arrives at 57s. An early
		// manifest must not start a temporary stream that delays or interrupts it.
		{name: "large healthy camera waits for ordinary subscription", declaredWidth: 4097, manifestOnly: true, crossing: true,
			firstPicture: large, validPicture: large, sendOn: 2, want: retried},
		{name: "large cut scans crossing the retry", declaredWidth: 4097, manifestOnly: true, crossing: true,
			firstPicture: halfScan(large), validPicture: large, sendOn: 2, want: retried},
		{name: "large camera with periodic sibling", declaredWidth: 4097, manifestOnly: true, periodicSibling: true,
			validPicture: large, sendOn: 2, want: retried},
		{name: "large camera follows changed port", declaredWidth: 4097, manifestOnly: true, change: 55 * time.Second,
			validPicture: large, sendOn: 2, want: retried},
		{name: "cancel after large camera manifest", declaredWidth: 4097, manifestOnly: true, stop: 50 * time.Second, want: early},
		{name: "large mode discarded by input selection", declaredWidth: 4097, alternateMode: true, sendOn: 1, want: early},
		{name: "large camera setup ends during lookup", declaredWidth: 4097, manifestOnly: true,
			setup: 12500 * time.Millisecond, validPicture: large, sendOn: 2, want: retried},
		// A cut picture alone does not close the subscription. If nothing
		// else arrives, the 15s startup timer expires at 73s and the
		// one-second discovery window refreshes the route before retrying.
		{name: "slow setup with large cut scan refreshes port", declaredWidth: 4097, change: 57500 * time.Millisecond,
			setup: 14 * time.Second, retrySetup: 14 * time.Second, firstPicture: halfScan(large),
			validPicture: large, sendOn: 2, want: []time.Duration{44 * time.Second, 74 * time.Second}},
		{name: "slow setup with unexpected large cut scan", declaredWidth: 4096,
			setup: 14 * time.Second, retrySetup: 14 * time.Second, firstPicture: halfScan(large),
			validPicture: large, sendOn: 2, want: []time.Duration{44 * time.Second, 74 * time.Second}},
		{name: "slow setup with unexpected large scan after another sensor delivers", periodicSibling: true,
			setup: 14 * time.Second, retrySetup: 14 * time.Second, firstPicture: halfScan(large),
			validPicture: large, sendOn: 2, want: []time.Duration{44 * time.Second, 74 * time.Second}},
		{name: "slow setup still rejects small half scan", setup: 33 * time.Second,
			firstPicture: halfScan(picture), sampleDelay: 2 * time.Second, sendOn: 1, want: early},
		{name: "large camera ordinary launch", declaredWidth: 4097, pinned: true,
			validPicture: large, sendOn: 1, want: []time.Duration{0}},
		{name: "large camera ordinary launch passes through bytes", declaredWidth: 4097, pinned: true,
			validPicture: halfScan(large), sendOn: 1, want: []time.Duration{0}},
		{name: "unexpected large picture crossing the retry", firstPicture: large, crossing: true,
			validPicture: large, sendOn: 2, want: retried},
		{name: "unexpected large cut scans crossing the retry", firstPicture: halfScan(large), crossing: true,
			validPicture: large, sendOn: 2, want: retried},
		{name: "verified picture after an unexpected large one", firstPicture: large, sampleDelay: 2 * time.Second, sendOn: 1, want: early},
		{name: "good picture follows a broken one", firstPicture: truncated, sampleDelay: 2 * time.Second, sendOn: 1, want: early},
		{name: "broken picture then both sessions silent", firstPicture: truncated, want: retried},
		// The empty lookup ends at 57s. A five-second browse without a
		// route, one poll and the LAN preference window finish at 64s.
		{name: "route withdrawn during scheduled lookup", loseRoute: true, sendOn: 2,
			want: []time.Duration{44 * time.Second, 64 * time.Second}},
		{name: "both camera sessions silent", want: retried},
		{name: "camera delivers during lookup", sampleDelay: 12500 * time.Millisecond, sendOn: 1, want: early},
		{name: "acknowledged during lookup", setup: 12500 * time.Millisecond, sendOn: 2, want: retried},
		{name: "acknowledged just after lookup", setup: 13100 * time.Millisecond, sendOn: 2,
			want: []time.Duration{44 * time.Second, 73100 * time.Millisecond}},
		{name: "slow setup then silence refreshes port", setup: 33 * time.Second, change: 79 * time.Second, sendOn: 2,
			want: []time.Duration{44 * time.Second, 93 * time.Second}},
		{name: "slow setup then delayed first frame", setup: 33 * time.Second, sampleDelay: 14 * time.Second, sendOn: 1, want: early},
		// A temporary refusal (including an immediate EOF) should give the
		// complete channel list its ordinary attempt before degrading to media.
		{name: "mixed stream closes before lookup", mixed: true, sendOn: 2, want: retried},
		{name: "mixed stream closes during lookup", mixed: true, setup: 12500 * time.Millisecond, sendOn: 2, want: retried},
		{name: "mixed stream closes just after lookup", mixed: true, setup: 13100 * time.Millisecond, sendOn: 2,
			want: []time.Duration{44 * time.Second, 58100 * time.Millisecond}},
		{name: "mixed stream closes after slow setup", mixed: true, setup: 33 * time.Second, change: 77500 * time.Millisecond, sendOn: 2,
			want: []time.Duration{44 * time.Second, 78 * time.Second}},
		{name: "regular mixed retry itself stays silent", mixed: true, setup: 33 * time.Second,
			want: []time.Duration{44 * time.Second, 78 * time.Second}},
		{name: "canceled while awaiting late sample", setup: 33 * time.Second, stop: 78 * time.Second, want: early},
		{name: "silent periodic sensor", generic: true, rate: 10, sendOn: 2, want: retried},
		{name: "quiet event sensor", generic: true, change: 45 * time.Second, want: early},
		{name: "slow quiet event sensor", generic: true, setup: 33 * time.Second, want: early},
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
				camera := &retryCamera{}
				sink := &pickySink{accept: map[uint32]bool{1: true, 3: true}}
				var opened int
				var dials []time.Duration
				var sessions []*fakeWendycomClient
				sup := NewSupervisor(zap.NewNop(), camera, func(pair SensorPairing, addr string) (SensorTransport, error) {
					if n := len(sessions); n > 0 && sessions[n-1].closeCount() != 1 {
						t.Fatal("overlapping sessions")
					}
					if tc.change > 0 && time.Since(start) >= tc.change && addr != "[fd45:b891:567f::5]:5055" {
						t.Fatalf("redialed stale address %q", addr)
					}
					dials = append(dials, time.Since(start))
					client := nativeVideoClient()
					sessions = append(sessions, client)
					if tc.declaredWidth != 0 {
						camera := client.manifest.Sensors[0]
						if tc.alternateMode {
							// Same input, so the lower channel takes precedence.
							camera = &sensorpb.SensorDescriptor{ChannelId: 2, InputId: camera.InputId,
								Format: &sensorpb.SensorDescriptor_Video{Video: &sensorpb.VideoFormat{Codec: sensorpb.VideoFormat_MJPEG}}}
							client.manifest.Sensors = append(client.manifest.Sensors, camera)
						}
						v := camera.GetVideo()
						v.Width, v.Height = tc.declaredWidth, 2160
					}
					if tc.generic {
						// An unaccepted periodic channel must not change the event-only case.
						ds := genericDescriptors(1, 2)
						ds[0].GetSensor().RateHz = tc.rate
						ds[1].InputId, ds[1].GetSensor().RateHz = 2, 20
						client.manifest.Sensors = ds
					} else if tc.mixed || tc.periodicSibling {
						ch := genericDescriptors(3)[0]
						ch.InputId = 3
						if tc.periodicSibling {
							ch.GetSensor().RateHz = 10
						}
						client.manifest.Sensors = append(client.manifest.Sensors, ch)
					}
					client.onSubscribe = func() {
						if tc.firstPicture != nil && len(sessions) == 1 {
							first := wholeFrame(1, 1)
							first.Payload = tc.firstPicture
							if tc.periodicSibling {
								sibling := wholeFrame(3, 1)
								sibling.Payload = []byte{1}
								client.send(sibling)
								time.AfterFunc(500*time.Millisecond, func() { client.send(first) })
							} else if tc.crossing {
								second := wholeFrame(1, 2)
								second.Payload = tc.firstPicture
								time.AfterFunc(12500*time.Millisecond, func() { client.send(first) })
								time.AfterFunc(13500*time.Millisecond, func() { client.send(second) })
							} else {
								client.send(first)
							}
						}
						if tc.mixed && len(sessions) == 1 {
							client.dropOff() // acknowledged, then closed before the first sample
							return
						}
						if len(sessions) != tc.sendOn {
							return
						}
						for _, id := range client.subscribed[0] {
							frame := wholeFrame(id, 2)
							frame.Payload = []byte{1}
							if id == 1 && !tc.generic {
								frame.Payload = picture
								if tc.validPicture != nil {
									frame.Payload = tc.validPicture
								}
							}
							if tc.sampleDelay > 0 {
								time.AfterFunc(tc.sampleDelay, func() { client.send(frame) })
							} else {
								client.send(frame)
							}
						}
					}
					return &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI,
						connect: func(ctx context.Context) (wendycomClient, error) {
							setup := tc.retrySetup
							if len(sessions) == 1 {
								setup = tc.setup
							} else if tc.mixed && len(sessions) == 2 {
								setup = 33 * time.Second // fresh handshake for the second subscription
							}
							if setup > 0 {
								select {
								case <-ctx.Done():
									return nil, ctx.Err()
								case <-time.After(setup):
								}
							}
							return client, nil
						}}, nil
				}, func(string) ros2camera.CameraWriter {
					opened++
					return camera
				}, nil)
				sup.SetGenericSink(sink)
				sup.SetMeshSources(func() []models.LANDevice {
					elapsed := time.Since(start)
					if elapsed < 42750*time.Millisecond || (tc.loseRoute && elapsed >= 56500*time.Millisecond && elapsed < 57500*time.Millisecond) {
						return nil
					}
					port := 5054
					if tc.change > 0 && time.Since(start) >= tc.change {
						port++
					}
					source := models.LANDevice{PrincipalURI: meshSourcePrincipal, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: port}
					if tc.manifestOnly {
						source.Addresses = []string{"fd45:b891:567f::6"} // do not try a second early route
					}
					return []models.LANDevice{source}
				})
				if tc.firstPicture != nil {
					check := 45*time.Second + tc.setup
					if tc.crossing {
						check = 56750 * time.Millisecond
					}
					time.AfterFunc(check, func() {
						// A successful sibling sample establishes the pairing.
						// A damaged JPEG alone must leave it disconnected.
						if got := sup.IsPairingConnected(p); got != tc.periodicSibling {
							t.Errorf("connected after damaged JPEG = %t, sibling delivered = %t", got, tc.periodicSibling)
						}
					})
				}
				stop := tc.stop
				if stop == 0 {
					stop = 130 * time.Second
				}
				ctx, cancel := context.WithTimeout(context.Background(), stop)
				defer cancel()
				addr := ""
				if tc.pinned {
					addr = "[fd45:b891:567f::5]:5054"
				}
				if err := sup.RunPairing(ctx, p, addr); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				wantSamples := 0
				if tc.sendOn > 0 {
					wantSamples = 1
					if tc.mixed {
						wantSamples = 2
					}
				}
				if tc.manifestOnly && opened != len(sessions)-1 {
					t.Errorf("opened %d camera writers for %d sessions including the early manifest", opened, len(sessions))
				}
				if (tc.declaredWidth != 0 || tc.validPicture != nil) && tc.sendOn > 0 {
					wantFirst := tc.want[tc.sendOn-1]
					if tc.sendOn == 1 {
						wantFirst += tc.setup
					} else {
						wantFirst += tc.retrySetup
					}
					if got := camera.first.Sub(start); got != wantFirst {
						t.Errorf("first picture at %v, want %v", got, wantFirst)
					}
				}
				if tc.periodicSibling {
					wantMounts := len(sessions)
					if tc.manifestOnly {
						wantMounts--
					}
					if len(sink.frames) != wantMounts || sink.released != wantMounts {
						t.Errorf("generic sibling frames %v, releases %d, want %d", sink.frames, sink.released, wantMounts)
					}
					wantSamples += wantMounts
				}
				if !slices.Equal(dials, tc.want) || camera.frames+len(sink.frames) != wantSamples || sup.IsPairingConnected(p) {
					t.Fatalf("dials %v, camera frames %d, generic samples %v", dials, camera.frames, sink.frames)
				}
				if tc.validPicture != nil && !bytes.Equal(camera.firstData, tc.validPicture) {
					t.Fatal("readiness check changed the camera payload")
				}
				if tc.firstPicture != nil && tc.sendOn > 0 && tc.validPicture == nil {
					got, err := jpeg.Decode(bytes.NewReader(camera.firstData))
					if err != nil {
						t.Fatal("recovered picture did not decode", err)
					}
					_, green, _, _ := got.At(16, 24).RGBA()
					_, _, blue, _ := got.At(48, 24).RGBA()
					if green < 200*257 || blue < 200*257 {
						t.Fatal("recovered picture is missing the expected green and blue pixels")
					}
				}
				for i, client := range sessions {
					wantSubscribe := 1
					if tc.manifestOnly && i == 0 {
						wantSubscribe = 0
					}
					if len(client.subscribed) != wantSubscribe {
						t.Fatalf("session %d subscriptions %v, want %d", i, client.subscribed, wantSubscribe)
					}
					wantUnsubscribe := wantSubscribe
					if tc.mixed && i == 0 {
						wantUnsubscribe = 0 // the peer already closed
					}
					if client.closeCount() != 1 || client.listenerCount() != 0 || len(client.unsubscribes()) != wantUnsubscribe {
						t.Fatal("subscription not cleaned up")
					}
				}
				if tc.mixed {
					if !slices.Equal(sessions[0].subscribed[0], []uint32{1, 3}) || !slices.Equal(sessions[1].subscribed[0], []uint32{1, 3}) {
						t.Fatalf("subscriptions %v then %v", sessions[0].subscribed, sessions[1].subscribed)
					}
				}
			})
		})
	}
}

// The pairing is connected after any delivery. The speculative stream keeps
// its retry until every accepted continuous channel has delivered.
func TestMeshRetryPartialSubscription(t *testing.T) {
	early := []time.Duration{44 * time.Second}
	retry := []time.Duration{44 * time.Second, 57 * time.Second}
	picture := liteCameraJPEG(t, 0)
	for _, tc := range []struct {
		name             string
		rate             uint32
		first            []uint32 // camera 1, generic sensor 3, after any over-budget burst
		largePicture     bool
		overBudgetFrames int // first subscription, one picture per second
		shortScan        bool
		drop             bool
		reconnectAt      time.Duration
		busyUntil, setup time.Duration
		lanAt            time.Duration
		want             []time.Duration
		frames, samples  int
	}{
		{name: "button before camera", first: []uint32{3}, want: retry, frames: 1, samples: 2},
		{name: "button quiet", first: []uint32{1}, want: early, frames: 1},
		{name: "camera before periodic sensor", rate: 10, first: []uint32{1, 1}, want: retry, frames: 3, samples: 1},
		{name: "periodic sensor before camera", rate: 10, first: []uint32{3}, want: retry, frames: 1, samples: 2},
		{name: "both ready", rate: 10, first: []uint32{1, 3}, want: early, frames: 1, samples: 1},
		{name: "other sensor cannot confirm an unexpected large picture", rate: 10, first: []uint32{1, 3}, largePicture: true, want: retry, frames: 1, samples: 2},
		// First frame at 77s. Keep sending through 159s, or go quiet at
		// 79s. A missing sibling still has its original 92s deadline.
		{name: "over budget camera keeps streaming", setup: 33 * time.Second, overBudgetFrames: 83, want: early, frames: 83},
		// Frames at 77–109s, then the board drops at 110s. A healthy
		// stream resets backoff before the next LAN-first lookup.
		{name: "over budget stream resets backoff after disconnect", setup: 33 * time.Second, overBudgetFrames: 33,
			reconnectAt: 111500 * time.Millisecond, want: []time.Duration{44 * time.Second, 112 * time.Second}, frames: 34, samples: 1},
		{name: "over budget short scans cannot keep the connection alive", setup: 33 * time.Second, overBudgetFrames: 14, shortScan: true,
			want: []time.Duration{44 * time.Second, 93 * time.Second}, frames: 1, samples: 1},
		{name: "over budget burst then silence", setup: 33 * time.Second, overBudgetFrames: 3,
			want: []time.Duration{44 * time.Second, 95 * time.Second}, frames: 4, samples: 1},
		{name: "over budget burst then verified picture and silence", setup: 33 * time.Second, overBudgetFrames: 3,
			first: []uint32{1}, want: early, frames: 4},
		{name: "over budget burst with silent sibling", setup: 33 * time.Second, overBudgetFrames: 3, rate: 10,
			want: []time.Duration{44 * time.Second, 93 * time.Second}, frames: 4, samples: 1},
		{name: "periodic sensor temporarily busy", rate: 10, busyUntil: 45 * time.Second, want: retry, frames: 1, samples: 1},
		{name: "button temporarily busy", busyUntil: 45 * time.Second, want: retry, frames: 1, samples: 1},
		{name: "scheduled LAN confirmation survives refusal", rate: 10, lanAt: 54750 * time.Millisecond,
			busyUntil: 57500 * time.Millisecond, setup: 2 * time.Second,
			want: []time.Duration{55 * time.Second, 57 * time.Second}, frames: 1, samples: 1},
		{name: "refusal just after lookup", rate: 10, busyUntil: 58 * time.Second, setup: 13100 * time.Millisecond,
			want: []time.Duration{44 * time.Second, 58100 * time.Millisecond}, frames: 1, samples: 1},
		{name: "refusal after slow setup", rate: 10, busyUntil: 78 * time.Second, setup: 33 * time.Second,
			want: []time.Duration{44 * time.Second, 78 * time.Second}, frames: 1, samples: 1},
		{name: "permanent refusal falls back to camera", rate: 10, busyUntil: time.Hour,
			want: []time.Duration{44 * time.Second, 57 * time.Second, 57 * time.Second}, frames: 1},
		{name: "permanent refusal after slow setup", rate: 10, busyUntil: time.Hour, setup: 33 * time.Second,
			want: []time.Duration{44 * time.Second, 78 * time.Second, 111 * time.Second}, frames: 1},
		{name: "partial stream drops during lookup", first: []uint32{3}, drop: true, want: retry, frames: 1, samples: 2},
		{name: "healthy short stream resets backoff", rate: 10, first: []uint32{1, 3}, drop: true,
			want: []time.Duration{44 * time.Second, 58500 * time.Millisecond}, frames: 2, samples: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var progressive []byte
			if tc.overBudgetFrames > 0 {
				var err error
				progressive, err = overBudgetRetryJPEG()
				if err != nil {
					t.Fatal(err)
				}
				if tc.shortScan {
					scan := bytes.Index(progressive, []byte{0xff, 0xda})
					progressive = append(bytes.Clone(progressive[:scan+64]), 0xff, 0xd9)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				saved := browseContinuousFn
				defer func() { browseContinuousFn = saved }()
				browseContinuousFn = func(ctx context.Context, serviceType string) (<-chan discovery.MDNSService, error) {
					var sightings []discovery.MDNSService
					if tc.lanAt > 0 && time.Since(start) >= tc.lanAt {
						// LAN answers at 55s and again on the scheduled lookup
						// at 56s. An extra browse at refusal would miss it.
						if time.Since(start) > 56*time.Second {
							t.Error("repeated the completed LAN lookup")
						} else {
							sightings = append(sightings, discovery.MDNSService{IPAddress: "192.0.2.99", Port: 9000, TXTRecords: map[string]string{
								"principal": meshSourcePrincipal, "tenant": "11111111-2222-4333-8444-555555555555", "mtls": "true", "caps": "sensors",
							}})
						}
					}
					browse, _ := scriptedBrowse(t, sightings...)
					return browse(ctx, serviceType)
				}
				p := SensorPairing{SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}
				camera := &retryCamera{}
				sink := &pickySink{accept: map[uint32]bool{3: true}}
				var dials []time.Duration
				var sessions []*fakeWendycomClient
				var busyRequests [][]uint32
				sup := NewSupervisor(zap.NewNop(), camera, func(pair SensorPairing, addr string) (SensorTransport, error) {
					if tc.lanAt > 0 && addr != "192.0.2.99:9000" {
						t.Fatalf("lost confirmed LAN target, dialed %s", addr)
					}
					if n := len(sessions); n > 0 && sessions[n-1].closeCount() != 1 {
						t.Fatal("overlapping sessions")
					}
					dials = append(dials, time.Since(start))
					client := nativeVideoClient()
					ch := genericDescriptors(3)[0]
					ch.InputId, ch.GetSensor().RateHz = 3, tc.rate
					client.manifest.Sensors = append(client.manifest.Sensors, ch)
					if tc.overBudgetFrames > 0 && len(sessions) == 0 {
						v := client.manifest.Sensors[0].GetVideo()
						v.Width, v.Height, v.Fps = 5120, 2880, 1
					}
					client.onSubscribe = func() {
						ids := client.subscribed[0]
						if len(sessions) == 1 {
							ids = tc.first
							for i := range tc.overBudgetFrames {
								frame := wholeFrame(1, uint32(i+1))
								frame.Payload = progressive
								time.AfterFunc(time.Duration(i)*time.Second, func() { client.send(frame) })
							}
							if tc.drop {
								time.AfterFunc(12500*time.Millisecond, client.dropOff)
							}
							if tc.reconnectAt > 0 {
								time.AfterFunc(time.Duration(tc.overBudgetFrames)*time.Second, client.dropOff)
							}
						}
						for i, id := range ids {
							frame := wholeFrame(id, uint32(i+1))
							frame.Payload = []byte{1}
							if id == 1 {
								frame.Payload = picture
								if tc.largePicture && len(sessions) == 1 {
									frame.Payload = largeRetryJPEG()
								}
							}
							if tc.overBudgetFrames > 0 && len(sessions) == 1 {
								frame.FrameSeq += uint32(tc.overBudgetFrames)
								time.AfterFunc(time.Duration(tc.overBudgetFrames)*time.Second, func() { client.send(frame) })
								continue
							}
							client.send(frame)
						}
					}
					return &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI,
						connect: func(ctx context.Context) (wendycomClient, error) {
							if len(sessions) > 0 && time.Since(start) < tc.reconnectAt {
								return nil, syscall.ECONNREFUSED
							}
							sessions = append(sessions, client)
							if tc.setup > 0 {
								select {
								case <-ctx.Done():
									return nil, ctx.Err()
								case <-time.After(tc.setup):
								}
							}
							if time.Since(start) < tc.busyUntil {
								return mixedSubscriptionClient{client, true, &busyRequests}, nil
							}
							return client, nil
						}}, nil
				}, func(string) ros2camera.CameraWriter { return camera }, nil)
				sup.SetGenericSink(sink)
				sup.SetMeshSources(func() []models.LANDevice {
					if time.Since(start) < max(42750*time.Millisecond, tc.lanAt) {
						return nil
					}
					return []models.LANDevice{{PrincipalURI: meshSourcePrincipal, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: 5054}}
				})
				time.AfterFunc(45*time.Second, func() {
					if sup.IsPairingConnected(p) != (tc.busyUntil == 0 && tc.setup == 0) {
						t.Error("pairing status did not reflect the early subscription")
					}
				})
				ctx, cancel := context.WithTimeout(context.Background(), 160*time.Second)
				defer cancel()
				if err := sup.RunPairing(ctx, p, ""); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if !slices.Equal(dials, tc.want) || camera.frames != tc.frames || len(sink.frames) != tc.samples {
					t.Fatalf("dials %v, frames %d, samples %v", dials, camera.frames, sink.frames)
				}
				if tc.overBudgetFrames > 0 && !tc.shortScan && (camera.first.Sub(start) != 77*time.Second || !bytes.Equal(camera.firstData, progressive)) {
					t.Fatalf("expected the original progressive JPEG at 77s, got %d bytes at %v", len(camera.firstData), camera.first.Sub(start))
				}
				if tc.reconnectAt > 0 && camera.last.Sub(start) != 145*time.Second {
					t.Fatalf("camera resumed at %v, want 145s", camera.last.Sub(start))
				}
				wantReleases := len(sessions)
				if tc.busyUntil == time.Hour {
					wantReleases-- // the final media-only session never mounts the generic channel
					if !slices.EqualFunc(busyRequests, [][]uint32{{1, 3}, {1, 3}, {1}}, slices.Equal) {
						t.Fatalf("subscription requests %v", busyRequests)
					}
					if got, want := camera.first.Sub(start), tc.want[2]+tc.setup; got != want {
						t.Fatalf("camera fallback delivered at %v, want %v", got, want)
					}
				}
				if sup.IsPairingConnected(p) || sink.released != wantReleases {
					t.Fatal("pairing or generic sink retained after cancellation")
				}
				for _, client := range sessions {
					if client.closeCount() != 1 || client.listenerCount() != 0 {
						t.Fatal("retained subscription")
					}
				}
			})
		})
	}
}

// A stalled early handshake must not hide a new endpoint from the lookup
// that would normally start at 56s. Slow handshakes are normal on routed BLE.
func TestMeshRetryPendingSetup(t *testing.T) {
	const (
		original    = "[fd45:b891:567f::5]:5054"
		replacement = "[fd45:b891:567f::5]:5055"
		lan         = "192.0.2.99:9000"
	)
	type dial struct {
		at     time.Duration
		target string
	}
	early := dial{44 * time.Second, original}
	current := dial{57 * time.Second, replacement}
	earlyLAN := dial{43 * time.Second, lan}
	earlyFallback := dial{43 * time.Second, original}
	scheduledLAN := dial{56 * time.Second, lan}
	lateLAN := dial{55 * time.Second, lan}
	retryLAN := dial{57 * time.Second, lan}
	boundedFallback := dial{scheduledLAN.at + liteclient.SensorSourceSetupTimeout, original}
	handshakeEOF := fmt.Errorf("SensorLink handshake: WendyCom protocol exchange: reading header: %w", io.EOF)
	for _, tc := range []struct {
		name                          string
		change, lanAt, setup, stop    time.Duration
		refuseLANUntil, lanDelay      time.Duration // LAN keeps advertising while it refuses connections
		serviceBusyUntil, retryDelay  time.Duration
		confirmDelay                  time.Duration
		handshakeErr                  error
		timeout, manifestEOF, keepLAN bool
		want                          []dial
		frame                         time.Duration
	}{
		{name: "handshake closes after scheduled LAN confirmation", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, handshakeErr: handshakeEOF, setup: 33 * time.Second,
			want: []dial{lateLAN, retryLAN}, frame: 59 * time.Second},
		{name: "brief EOF then a slower LAN handshake with mesh stalled", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, handshakeErr: handshakeEOF, retryDelay: 14 * time.Second, setup: 80 * time.Second,
			want: []dial{lateLAN, retryLAN}, frame: 71 * time.Second},
		{name: "two eight second LAN handshakes", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 63500 * time.Millisecond, handshakeErr: handshakeEOF, lanDelay: 8 * time.Second, setup: 33 * time.Second,
			want: []dial{lateLAN, {63 * time.Second, lan}}, frame: 71 * time.Second},
		{name: "brief LAN reset", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, handshakeErr: syscall.ECONNRESET, setup: 33 * time.Second,
			want: []dial{lateLAN, retryLAN}, frame: 59 * time.Second},
		{name: "handshake closes just before scheduled lookup", lanAt: 54 * time.Second, keepLAN: true,
			serviceBusyUntil: 56500 * time.Millisecond, lanDelay: 1900 * time.Millisecond, handshakeErr: io.ErrUnexpectedEOF,
			setup: 33 * time.Second, retryDelay: 33 * time.Second,
			want: []dial{{54 * time.Second, lan}, {55900 * time.Millisecond, original}, scheduledLAN}, frame: 89 * time.Second},
		{name: "handshake closes while LAN confirmation is in flight", lanAt: lateLAN.at, keepLAN: true, confirmDelay: 500 * time.Millisecond,
			serviceBusyUntil: 56500 * time.Millisecond, lanDelay: 1250 * time.Millisecond, handshakeErr: io.ErrUnexpectedEOF,
			retryDelay: 80 * time.Second, setup: 33 * time.Second, stop: 180 * time.Second,
			want: []dial{lateLAN, {56500 * time.Millisecond, lan}, boundedFallback}, frame: boundedFallback.at + 33*time.Second},
		{name: "handshake closes without LAN confirmation", lanAt: lateLAN.at,
			serviceBusyUntil: time.Hour, lanDelay: 1250 * time.Millisecond, handshakeErr: handshakeEOF, setup: 33 * time.Second,
			want: []dial{lateLAN, {57 * time.Second, original}}, frame: 90 * time.Second},
		{name: "repeated handshake EOF falls back once to current mesh", lanAt: lateLAN.at, keepLAN: true, change: 58 * time.Second,
			serviceBusyUntil: time.Hour, handshakeErr: handshakeEOF, setup: 33 * time.Second,
			want: []dial{lateLAN, retryLAN, {59 * time.Second, replacement}}, frame: 92 * time.Second},
		{name: "canceled during LAN handshake retry", lanAt: lateLAN.at, keepLAN: true, stop: 58 * time.Second,
			serviceBusyUntil: time.Hour, handshakeErr: handshakeEOF, want: []dial{lateLAN, retryLAN}},
		{name: "stalled LAN handshake retry preserves mesh setup budget", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, handshakeErr: handshakeEOF, retryDelay: 80 * time.Second, setup: 33 * time.Second, stop: 180 * time.Second,
			want: []dial{lateLAN, retryLAN, boundedFallback}, frame: boundedFallback.at + 33*time.Second},
		{name: "slow handshake EOF still gets one LAN retry", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: 73500 * time.Millisecond, lanDelay: 18 * time.Second, handshakeErr: handshakeEOF, setup: 33 * time.Second,
			want: []dial{lateLAN, {73 * time.Second, lan}}, frame: 91 * time.Second},
		{name: "two slow handshake EOFs fall back to mesh", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: time.Hour, lanDelay: 18 * time.Second, handshakeErr: handshakeEOF, setup: 33 * time.Second,
			want: []dial{lateLAN, {73 * time.Second, lan}, {91 * time.Second, original}}, frame: 124 * time.Second},
		{name: "slow handshake timeout goes straight to mesh", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: time.Hour, lanDelay: 18 * time.Second, handshakeErr: fmt.Errorf("handshake: %w", context.DeadlineExceeded), setup: 33 * time.Second,
			want: []dial{lateLAN, {73 * time.Second, original}}, frame: 106 * time.Second},
		{name: "rejected certificate goes straight to mesh", lanAt: lateLAN.at, keepLAN: true,
			serviceBusyUntil: time.Hour, handshakeErr: ErrSourceRejectedCertificate, setup: 33 * time.Second,
			want: []dial{lateLAN, {57 * time.Second, original}}, frame: 90 * time.Second},
		{name: "manifest closes after scheduled LAN confirmation", lanAt: 55 * time.Second, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, manifestEOF: true, setup: 33 * time.Second,
			want: []dial{{55 * time.Second, lan}, {57 * time.Second, lan}}, frame: 59 * time.Second},
		{name: "camera temporarily busy on confirmed LAN", lanAt: 55 * time.Second, keepLAN: true,
			serviceBusyUntil: 57500 * time.Millisecond, setup: 33 * time.Second,
			want: []dial{{55 * time.Second, lan}, {57 * time.Second, lan}}, frame: 59 * time.Second},
		{name: "camera still busy on confirmed LAN falls back once", lanAt: 55 * time.Second, keepLAN: true,
			serviceBusyUntil: time.Hour, setup: 33 * time.Second,
			want: []dial{{55 * time.Second, lan}, {57 * time.Second, lan}, {59 * time.Second, original}}, frame: 92 * time.Second},
		{name: "signed port changed", change: 45 * time.Second, setup: 60 * time.Second, timeout: true,
			want: []dial{early, current}, frame: 57 * time.Second},
		{name: "port changed during scheduled LAN browse", change: 56500 * time.Millisecond, setup: 60 * time.Second, timeout: true,
			want: []dial{early, current}, frame: 57 * time.Second},
		{name: "LAN returns during stalled mesh setup", lanAt: 56 * time.Second, setup: 60 * time.Second, timeout: true,
			want: []dial{early, {56 * time.Second, lan}}, frame: 56 * time.Second},
		{name: "same LAN address ready after early refusal", lanAt: 43 * time.Second, refuseLANUntil: 45 * time.Second, setup: 80 * time.Second, timeout: true,
			want: []dial{earlyLAN, earlyFallback, scheduledLAN}, frame: 56 * time.Second},
		{name: "second LAN refusal still reaches slow mesh", lanAt: 43 * time.Second, refuseLANUntil: time.Hour, setup: 33 * time.Second,
			want: []dial{earlyLAN, earlyFallback, scheduledLAN, {56 * time.Second, original}}, frame: 89 * time.Second},
		{name: "pending LAN times out after the scheduled lookup", lanAt: 43 * time.Second, refuseLANUntil: time.Hour,
			lanDelay: 18 * time.Second, setup: 33 * time.Second,
			want: []dial{earlyLAN, {61 * time.Second, original}}, frame: 94 * time.Second},
		{name: "full LAN setup timeout does not restart the fallback", lanAt: 43 * time.Second, refuseLANUntil: time.Hour,
			lanDelay: 80 * time.Second, setup: 33 * time.Second, stop: 240 * time.Second,
			want: []dial{earlyLAN, {118 * time.Second, original}}, frame: 151 * time.Second},
		{name: "LAN times out while the scheduled lookup is refreshing the fallback", lanAt: 43 * time.Second,
			setup: 13500 * time.Millisecond, timeout: true, change: 56750 * time.Millisecond,
			want: []dial{earlyLAN, current}, frame: 57 * time.Second},
		{name: "LAN manifest fails while the scheduled lookup is refreshing the fallback", lanAt: 43 * time.Second,
			setup: 13500 * time.Millisecond, manifestEOF: true, change: 56750 * time.Millisecond,
			want: []dial{earlyLAN, current}, frame: 57 * time.Second},
		{name: "port changed during stale LAN attempt", change: 45 * time.Second, lanAt: 43 * time.Second, setup: 15 * time.Second, timeout: true,
			want: []dial{earlyLAN, current}, frame: 57 * time.Second},
		{name: "LAN failure before scheduled retry", change: 45 * time.Second, lanAt: 43 * time.Second, setup: 5 * time.Second, timeout: true,
			want: []dial{earlyLAN, {48 * time.Second, replacement}}, frame: 48 * time.Second},
		{name: "slow LAN still advertised", lanAt: 43 * time.Second, keepLAN: true, setup: 33 * time.Second,
			want: []dial{earlyLAN}, frame: 76 * time.Second},
		{name: "stalled LAN no longer advertised", lanAt: 43 * time.Second, setup: 60 * time.Second, timeout: true,
			want: []dial{earlyLAN, {57 * time.Second, original}}, frame: 57 * time.Second},
		{name: "slow unchanged endpoint", setup: 33 * time.Second, want: []dial{early}, frame: 77 * time.Second},
		{name: "port changed after subscription", change: 45 * time.Second, want: []dial{early}, frame: 44 * time.Second},
		{name: "canceled during scheduled browse", setup: 60 * time.Second, timeout: true, stop: 56500 * time.Millisecond,
			want: []dial{early}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				p := SensorPairing{SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}
				saved := browseContinuousFn
				defer func() { browseContinuousFn = saved }()
				var lookups int
				browseContinuousFn = func(ctx context.Context, serviceType string) (<-chan discovery.MDNSService, error) {
					var sightings []discovery.MDNSService
					now := time.Since(start)
					if tc.handshakeErr != nil && now >= tc.lanAt {
						lookups++
						if lookups == 2 {
							time.Sleep(tc.confirmDelay)
						}
					}
					if tc.lanAt != 0 && (now == tc.lanAt || (tc.keepLAN || tc.refuseLANUntil > 0) && now > tc.lanAt) {
						sightings = append(sightings, discovery.MDNSService{IPAddress: "192.0.2.99", Port: 9000, TXTRecords: map[string]string{
							"principal": p.SourcePrincipalURI, "tenant": "11111111-2222-4333-8444-555555555555", "mtls": "true", "caps": "sensors",
						}})
					}
					browse, _ := scriptedBrowse(t, sightings...)
					return browse(ctx, serviceType)
				}
				client, camera := nativeVideoClient(), &retryCamera{}
				var failed *fakeWendycomClient
				var dials []dial
				var previous *wendycomTransport
				sup := NewSupervisor(zap.NewNop(), camera, func(pair SensorPairing, addr string) (SensorTransport, error) {
					if previous != nil && !previous.closed {
						t.Fatal("overlapping connection attempts")
					}
					dials = append(dials, dial{time.Since(start), addr})
					previous = &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI, connect: func(ctx context.Context) (wendycomClient, error) {
						if len(dials) == 1 {
							if deadline, ok := ctx.Deadline(); tc.stop == 0 && (!ok || time.Until(deadline) != 75*time.Second) {
								t.Fatalf("native setup budget changed: deadline %v", deadline)
							}
						}
						if tc.refuseLANUntil > 0 && addr == lan {
							if time.Since(start) < tc.refuseLANUntil {
								if tc.lanDelay > 0 {
									select {
									case <-ctx.Done():
										return nil, ctx.Err()
									case <-time.After(tc.lanDelay):
									}
								}
								return nil, errors.New("connection refused")
							}
							return client, nil
						}
						if tc.serviceBusyUntil > 0 && addr == lan {
							delay := tc.lanDelay
							if delay == 0 {
								delay = 2 * time.Second
							}
							if len(dials) > 1 && tc.retryDelay > 0 {
								delay = tc.retryDelay
							}
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-time.After(delay):
							}
							if time.Since(start) < tc.serviceBusyUntil {
								if tc.handshakeErr != nil {
									return nil, tc.handshakeErr
								}
								if tc.manifestEOF {
									failed = nativeVideoClient()
									failed.manifestFn = func(time.Duration) (*sensorpb.SensorManifest, error) { return nil, io.EOF }
									return failed, nil
								}
								busy := nativeVideoClient()
								busy.onSubscribe = nil
								busy.subscribeErr = errors.New("device returned error: device busy")
								return busy, nil
							}
							return client, nil
						}
						if len(dials) == 1 || tc.refuseLANUntil > 0 || tc.serviceBusyUntil > 0 {
							select {
							case <-ctx.Done():
								return nil, ctx.Err()
							case <-time.After(tc.setup):
							}
							if tc.timeout {
								return nil, errors.New("connection timed out")
							}
							if tc.manifestEOF && tc.serviceBusyUntil == 0 {
								failed = nativeVideoClient()
								failed.manifestFn = func(time.Duration) (*sensorpb.SensorManifest, error) {
									time.Sleep(10 * time.Millisecond)
									return nil, io.EOF
								}
								return failed, nil
							}
						}
						return client, nil
					}}
					return previous, nil
				}, func(string) ros2camera.CameraWriter { return camera }, nil)
				sup.SetMeshSources(func() []models.LANDevice {
					available := 42750 * time.Millisecond
					if tc.serviceBusyUntil > 0 {
						available = tc.lanAt
					}
					if time.Since(start) < available {
						return nil
					}
					port := 5054
					if tc.change > 0 && time.Since(start) >= tc.change {
						port = 5055
					}
					return []models.LANDevice{{PrincipalURI: meshSourcePrincipal, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: port}}
				})
				stop := tc.stop
				if stop == 0 {
					stop = 130 * time.Second
				}
				ctx, cancel := context.WithTimeout(context.Background(), stop)
				defer cancel()
				if err := sup.RunPairing(ctx, p, ""); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != stop {
					t.Fatalf("stopped at %s with %v", time.Since(start), err)
				}
				var frame time.Duration
				if !camera.first.IsZero() {
					frame = camera.first.Sub(start)
				}
				if !slices.Equal(dials, tc.want) || frame != tc.frame || previous == nil || !previous.closed {
					t.Fatalf("dials %v, frame at %v, want %v and %v", dials, frame, tc.want, tc.frame)
				}
				if tc.handshakeErr != nil && lookups != 2 {
					t.Fatalf("got %d lookups after route recovery, want one early and one scheduled", lookups)
				}
				if tc.manifestEOF && (failed == nil || failed.closeCount() != 1 || failed.listenerCount() != 0) {
					t.Fatal("failed manifest did not release its LAN connection")
				}
				wantFrames := 1
				if tc.frame == 0 {
					wantFrames = 0
				}
				if camera.frames != wantFrames || client.closeCount() != wantFrames || client.listenerCount() != 0 || sup.IsPairingConnected(p) {
					t.Fatalf("frames=%d, closes=%d, listeners=%d", camera.frames, client.closeCount(), client.listenerCount())
				}
			})
		})
	}
}
