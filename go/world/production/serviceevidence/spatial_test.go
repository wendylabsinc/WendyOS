package serviceevidence

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/world/production/spatialrecord"
)

func TestSpatialJSONExactOwnerRetentionAndReopen(t *testing.T) {
	cfg, clock := fixture(t)
	s := open(t, cfg)
	o := owner()
	o.Component = spatialrecord.ComponentType
	body := []byte(`{"ready":true,"epoch":1,"simulation_ns":123,"source":"original API JSON, not camera bytes"}`)
	r := request(body)
	r.ContentType = "application/json"
	put, err := s.Put(context.Background(), o, r)
	if err != nil || !put.Complete {
		t.Fatal("spatial JSON rejected", err)
	}
	ref, raw, err := s.ReadComplete(context.Background(), o, r.SHA256, r.Size, r.ContentType)
	if err != nil || ref != put.Reference || !bytes.Equal(raw, body) {
		t.Fatal("JSON bytes/reference changed", err)
	}
	for _, change := range []func(*Owner){func(v *Owner) { v.Component = "wendy.sensor.capture.v1" }, func(v *Owner) { v.Service = "other" }, func(v *Owner) { v.Stream = "other" }, func(v *Owner) { v.App = "other.app" }} {
		wrong := o
		change(&wrong)
		if got, err := s.Get(context.Background(), wrong, GetRequest{SHA256: r.SHA256, Length: MaxChunk}); err == nil || len(got.Data) != 0 {
			t.Fatal("cross-owner JSON disclosed")
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	clock.advance(5 * time.Second)
	s = open(t, cfg)
	got, err := s.Get(context.Background(), o, GetRequest{SHA256: r.SHA256, Offset: 5, Length: 11})
	if err != nil || got.Reference != put.Reference || !bytes.Equal(got.Data, body[5:16]) {
		t.Fatal("reopen changed ownership, bytes or original retention", err)
	}
	clock.advance(time.Hour)
	if got, err := s.Get(context.Background(), o, GetRequest{SHA256: r.SHA256, Length: MaxChunk}); !errors.Is(err, ErrUnavailable) || len(got.Data) != 0 {
		t.Fatal("expired JSON remained available", err)
	}
}

func TestJSONAllowedOnlyForSpatialComponent(t *testing.T) {
	for _, component := range []string{"wendy.sensor.capture.v1", "wendy.inference.claim.v1", "wendy.anything.v1", spatialrecord.ComponentType} {
		for _, mime := range []string{"application/json", "application/octet-stream", "text/plain", "image/png", "audio/wav"} {
			t.Run(component+"/"+mime, func(t *testing.T) {
				cfg, _ := fixture(t)
				s := open(t, cfg)
				o := owner()
				o.Component = component
				r := request([]byte(`{"source":"test"}`))
				r.ContentType = mime
				_, err := s.Put(context.Background(), o, r)
				allowed := component == spatialrecord.ComponentType && mime == "application/json" || component != spatialrecord.ComponentType && (mime == "image/png" || mime == "audio/wav")
				if (err == nil) != allowed {
					t.Fatalf("unexpected MIME admission allowed=%t err=%v", allowed, err)
				}
			})
		}
	}
}
