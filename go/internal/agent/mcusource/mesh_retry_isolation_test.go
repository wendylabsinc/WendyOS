package mcusource

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2camera"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"go.uber.org/zap"
)

func TestMeshRetryLargeJPEGIsolation(t *testing.T) {
	t.Run("release capacity", func(t *testing.T) { checkMeshJPEGIsolation(t, true, false) })
	t.Run("cancel while waiting", func(t *testing.T) { checkMeshJPEGIsolation(t, false, false) })
	t.Run("disconnect while waiting", func(t *testing.T) { checkMeshJPEGIsolation(t, false, true) })
}

func checkMeshJPEGIsolation(t *testing.T, finish, disconnect bool) {
	picture, err := overBudgetRetryJPEG()
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		if !largeJPEGDecodes.TryAcquire(largeJPEGBufferBytes) {
			t.Fatal("decode capacity already in use")
		}
		release := sync.OnceFunc(func() { largeJPEGDecodes.Release(largeJPEGBufferBytes) })
		defer release()

		start := time.Now()
		saved := browseContinuousFn
		defer func() { browseContinuousFn = saved }()
		browseContinuousFn = func(ctx context.Context, serviceType string) (<-chan discovery.MDNSService, error) {
			browse, _ := scriptedBrowse(t)
			return browse(ctx, serviceType)
		}
		p := SensorPairing{SourcePrincipalURI: meshSourcePrincipal, Transport: "wendycom"}
		client := nativeVideoClient()
		client.onSubscribe = nil
		second := client.manifest.Sensors[0]
		second.ChannelId, second.InputId = 2, 2
		first := cameraOnly(1).Sensors[0]
		first.ChannelId = 1
		v := first.GetVideo()
		v.Width, v.Height, v.Fps = 5120, 2880, 1
		ch := genericDescriptors(3)[0]
		ch.InputId, ch.GetSensor().RateHz = 3, 100
		client.manifest.Sensors = append(client.manifest.Sensors, first, ch)
		send := func(id, seq uint32, data []byte) {
			frame := wholeFrame(id, seq)
			frame.Payload = data
			client.send(frame)
		}

		large, small, sensor := &retryCamera{}, &keptFrames{}, &retrySensor{}
		var writers int
		var attempts atomic.Int32
		sup := NewSupervisor(zap.NewNop(), large, func(pair SensorPairing, _ string) (SensorTransport, error) {
			if attempts.Add(1) > 1 {
				return nil, errors.New("source offline")
			}
			return &wendycomTransport{logger: zap.NewNop(), sourcePrincipalURI: pair.SourcePrincipalURI,
				connect: func(context.Context) (wendycomClient, error) {
					time.Sleep(33 * time.Second)
					return client, nil
				}}, nil
		}, func(string) ros2camera.CameraWriter {
			writers++
			if writers == 1 {
				return large
			}
			return small
		}, nil)
		sup.SetGenericSink(sensor)
		sup.SetMeshSources(func() []models.LANDevice {
			if time.Since(start) < 42750*time.Millisecond {
				return nil
			}
			return []models.LANDevice{{PrincipalURI: p.SourcePrincipalURI, WendyLite: true, Sensorlink: true, IsMTLS: true, IPAddress: "fd45:b891:567f::5", Port: 5054}}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- sup.RunPairing(ctx, p, "") }()

		// The early connection starts at 44s. Setup outlasts discovery,
		// so its first 5K picture waits for capacity at 77s.
		time.Sleep(77 * time.Second)
		synctest.Wait()
		send(1, 1, picture)
		synctest.Wait()
		want := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
		for _, seq := range want {
			time.Sleep(10 * time.Millisecond)
			send(3, uint32(seq), []byte{seq})
			if seq%3 == 0 {
				send(2, uint32(seq/3), nativeVideoPicture())
			}
		}
		synctest.Wait()
		if large.frames != 0 || !bytes.Equal(sensor.readings, want) || len(small.frames) != 3 {
			t.Errorf("while 5K waits: large=%d, readings=%v, small=%d", large.frames, sensor.readings, len(small.frames))
		}
		for i, frame := range small.frames {
			if frame.Sequence != uint32(i+1) || !bytes.Equal(frame.Data, nativeVideoPicture()) {
				t.Errorf("wrong small picture at index %d, sequence %d", i, frame.Sequence)
			}
		}

		if finish {
			release()
			synctest.Wait()
			if large.frames != 1 || !bytes.Equal(large.firstData, picture) {
				t.Error("waiting picture did not reach its writer without further arrivals")
			}
		} else if disconnect {
			client.dropOff()
			synctest.Wait()
			if sup.IsPairingConnected(p) || client.closeCount() != 1 || client.listenerCount() != 0 {
				t.Error("disconnected source still waiting for decode capacity")
			}
			// Allow one second each for reconnect backoff and LAN discovery.
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if got := attempts.Load(); got != 2 {
				t.Errorf("dial attempts = %d, want 2 before releasing decode capacity", got)
			}
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		default:
			t.Fatal("pairing did not stop on cancellation")
		}
		release()
		synctest.Wait()
		if !finish && large.frames != 0 {
			t.Error("canceled picture reached its writer")
		}
		if !largeJPEGDecodes.TryAcquire(largeJPEGBufferBytes) {
			t.Fatal("cancellation retained decode capacity")
		}
		largeJPEGDecodes.Release(largeJPEGBufferBytes)
		wantUnsubscribe := client.subscribed
		if disconnect {
			wantUnsubscribe = nil // The peer is gone before cleanup.
		}
		if sup.IsPairingConnected(p) || sensor.released != 1 || client.closeCount() != 1 || client.listenerCount() != 0 ||
			len(client.subscribed) != 1 || !slices.EqualFunc(wantUnsubscribe, client.unsubscribes(), slices.Equal) {
			t.Error("cancellation retained the pairing, sensor or subscription")
		}
	})
}
