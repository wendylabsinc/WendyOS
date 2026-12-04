package sensorlinksim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/internal/authority"
	"github.com/wendylabsinc/wendy/go/world/internal/client"
	"github.com/wendylabsinc/wendy/go/world/internal/sensing"
	"github.com/wendylabsinc/wendy/go/world/internal/sensorlink"
	"github.com/wendylabsinc/wendy/go/world/internal/sensorlinkbridge"
	"github.com/wendylabsinc/wendy/go/world/internal/world"
)

// Exercise the production decoder, converter and replica together. The source
// is a protocol simulator, not an ESP32 firmware emulator or authenticated peer.
func TestWorldRecoveryAfterDroppedFrame(t *testing.T) {
	_, capture := fixture(t, 3)
	for i := range capture.Frames {
		capture.Frames[i].Sample.SampleNS = int64(250*time.Millisecond + time.Duration(i)*100*time.Millisecond)
	}
	anchor := time.Now().Add(-200 * time.Millisecond).Truncate(time.Microsecond)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	source := world.Source{Device: "gateway", App: "sensorlink", Service: capture.SensorID, Stream: "samples"}
	cfg := sensorlinkbridge.Config{
		Publisher: client.Config{URL: "http://127.0.0.1:1", Audience: "node-1", PrivateKey: key,
			Grant:                   authority.SignedGrant{Grant: authority.Grant{Domain: "simulation", Tenant: "test", Site: "synthetic-office", PublicKey: pub, Source: source}},
			AllowInsecureSimulation: true},
		Endpoint: "127.0.0.1:1", ChannelID: 1, SampleTemplate: capture.Frames[0].Sample,
		AnchorUnixUS: anchor.UnixMicro(), TimestampClock: "unix-us", ClockErrorUS: 1000,
		TTLMS: 1000, AllowInsecureSimulation: true,
	}
	converter, err := sensorlinkbridge.New(cfg, 1)
	if err != nil {
		t.Fatal(err)
	}
	server, peer := tcpPair(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := ServeConn(ctx, server, capture, Config{ChannelID: 1, Anchor: anchor, ChunkBytes: 64, Drop: &DropChunk{FrameSequence: 1, ChunkSequence: 1}})
		done <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("source: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("source did not stop")
		}
	})
	stream, err := sensorlink.Connect(ctx, peer, []uint32{1}, sensorlink.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := cfg.ValidateManifest(stream.Manifest); err != nil {
		t.Fatal(err)
	}
	var replica, physical *world.Replica
	var now time.Time
	var latest world.Component
	for _, index := range []int{0, 2} {
		frame, err := stream.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Seq != uint32(index) || !bytes.Equal(frame.Payload, capture.Frames[index].JPEG) {
			t.Fatalf("partial frame escaped or bytes changed: sequence %d", frame.Seq)
		}
		// World time is controlled independently of TCP scheduling.
		now = time.UnixMicro(int64(frame.TsUs)).Add(5 * time.Millisecond)
		component, err := converter.Convert(frame, now)
		if err != nil {
			t.Fatal(err)
		}
		sample, err := sensing.FromComponent(component)
		if err != nil {
			t.Fatal(err)
		}
		if sample.SensorLink.FrameSequence != uint32(index) || sample.Evidence.SHA256 != hash(frame.Payload) ||
			component.Provenance.Origin != world.Simulated || sample.RunID != capture.RunID ||
			!component.Timing.SampleTime.Equal(time.UnixMicro(int64(frame.TsUs))) {
			t.Fatal("World observation lost capture identity or simulation provenance")
		}
		if replica == nil {
			rc := world.Config{Tenant: "test", Site: "synthetic-office", ClockDomain: component.Timing.ClockDomain,
				Now: func() time.Time { return now }, MaxEntries: 20, Frames: []world.FrameRef{component.Frame}, AllowSynthetic: true}
			replica, err = world.NewReplica(rc)
			if err != nil {
				t.Fatal(err)
			}
			rc.AllowSynthetic = false
			physical, err = world.NewReplica(rc)
			if err != nil {
				t.Fatal(err)
			}
		}
		if _, err := physical.Apply(source, component); !errors.Is(err, world.ErrSynthetic) {
			t.Fatalf("physical replica admitted simulation: %v", err)
		}
		if result, err := replica.Apply(source, component); err != nil || result != world.Applied {
			t.Fatalf("apply: %s %v", result, err)
		}
		if result, err := replica.Apply(source, component); err != nil || result != world.Duplicate {
			t.Fatalf("duplicate: %s %v", result, err)
		}
		if got, ok, err := replica.Get(component.Key); err != nil || !ok || got.Version != component.Version {
			t.Fatalf("current observation missing: %v %v", ok, err)
		}
		latest = component
	}
	if _, err := stream.Next(ctx); !errors.Is(err, io.EOF) {
		t.Fatalf("end: %v", err)
	}
	now = latest.Timing.SampleTime.Add(latest.TTL + time.Second)
	if _, ok, err := replica.Get(latest.Key); err != nil || ok {
		t.Fatalf("stale observation visible: %v %v", ok, err)
	}
	if result, err := replica.Apply(source, latest); err != nil || result != world.Duplicate {
		t.Fatalf("expired duplicate: %s %v", result, err)
	}
	if _, ok, err := replica.Get(latest.Key); err != nil || ok {
		t.Fatal("replay renewed expired observation")
	}
}
