package mobile

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/macos/backend"
)

func TestWiFiJoinKeepsFailureOutcome(t *testing.T) {
	for _, outcome := range []backend.WiFiJoinOutcome{backend.WiFiJoinNotSent, backend.WiFiJoinRejected, backend.WiFiJoinUnconfirmed} {
		result := newDeviceWiFiJoinResult(outcome, errors.New("join failed"))
		if result.Outcome != outcome || result.Error != "join failed" {
			t.Fatalf("lost outcome: %+v", result)
		}
	}
	c := New()
	for _, name := range []string{"DeviceWiFiCreate", "DeviceWiFiRead", "DeviceWiFiJoin", "DeviceWiFiCancel", "DeviceWiFiClose"} {
		if c.methods[name] == nil {
			t.Errorf("missing Android adapter: %s", name)
		}
	}
}

func TestABIPreservesFailureClassification(t *testing.T) {
	for _, code := range []failure.Code{failure.CredentialsExpired, failure.NetworkUnavailable, failure.IdentityMismatch} {
		err := failure.Wrap(errors.New("original cause"), code, failure.SignIn)
		c := &Client{ready: true, methods: map[string]any{"Fail": func() error { return err }}}
		var out response
		if e := json.Unmarshal(c.Invoke([]byte(`{"method":"Fail","args":[]}`)), &out); e != nil {
			t.Fatal(e)
		}
		if out.Code != int32(code) || out.Remedy != int32(failure.SignIn) || out.Error != "original cause" {
			t.Fatalf("lost error classification: %+v", out)
		}
		events := previewEvents([]backend.Event{{Text: "original cause", Err: err}})
		if events[0].Code != int32(code) || events[0].Remedy != int32(failure.SignIn) {
			t.Fatalf("stream lost error classification: %+v", events)
		}
	}
}
