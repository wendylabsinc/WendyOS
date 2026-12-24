package simulator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

type resetResponseBody struct {
	io.Reader
	closed bool
}

func (b *resetResponseBody) Close() error { b.closed = true; return nil }

func TestResetRuntime(t *testing.T) {
	profile, err := vm.NewGo2RobotProfile("sha256:"+strings.Repeat("a", 64), "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		status int
		calls  int
		want   string
	}{
		{"ready", 200, 3, ""},
		{"recover unhealthy runtime", 200, 3, ""},
		{"wrong initial identity", 200, 1, "identity does not match"},
		{"changed identity", 200, 3, "identity does not match"},
		{"failed after reset", 200, 3, "robot runtime failed"},
		{"refused", 409, 2, "robot reset returned HTTP 409"},
		{"redirect", 307, 2, "robot reset returned HTTP 307"},
		{"cancel before mutation", 200, 1, "context canceled"},
		{"cancel after mutation", 200, 2, "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			calls := 0
			reply := &resetResponseBody{Reader: strings.NewReader("{}")}
			client := NewSandboxClient()
			client.Transport = runtimeProbe(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Scheme != "http" || r.URL.Host != "127.0.0.1:18000" {
					t.Fatalf("unexpected destination %s", r.URL)
				}
				if calls == 2 {
					if r.URL.Path != "/api/reset" || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" || r.Body == nil {
						t.Fatalf("invalid reset request: %s %s", r.Method, r.URL)
					}
					raw, err := io.ReadAll(r.Body)
					r.Body.Close()
					if err != nil || string(raw) != "{}" {
						t.Fatalf("reset body %q: %v", raw, err)
					}
					if tc.name == "cancel after mutation" {
						cancel()
					}
					return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"http://127.0.0.1:18001/"}}, Body: reply}, nil
				}
				if r.URL.Path != "/api/status" || r.Method != http.MethodGet || calls > 3 {
					t.Fatalf("unexpected request %d: %s %s", calls, r.Method, r.URL)
				}
				if calls == 3 && !reply.closed {
					t.Fatal("reset response left open during readiness check")
				}
				state := RuntimeStatus{
					VMName: "sample", Simulation: true, ProfileVersion: profile.Version,
					RobotKind: profile.Kind, SourceDigest: profile.SourceDigest, PolicyBundle: profile.PolicyBundle,
					World: profile.World, ClockMode: profile.ClockMode, Seed: profile.Seed, VisualDetail: profile.VisualDetail,
					DDSIsolation: DDSIsolation(profile.Kind), Healthy: true, Ready: true,
				}
				switch tc.name {
				case "wrong initial identity":
					state.VMName = "other"
				case "recover unhealthy runtime":
					state.Healthy = calls == 3
				case "changed identity":
					if calls == 3 {
						state.Seed++
					}
				case "failed after reset":
					if calls == 3 {
						state.Ready = false
						state.Error = "worker failed"
					}
				case "cancel before mutation":
					cancel()
				}
				raw, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})
			err := ResetRuntime(ctx, client, "sample", 18000, profile)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("reset error %v, want %q", err, tc.want)
			}
			if ctx.Err() == context.Canceled && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost cancellation: %v", err)
			}
			if calls != tc.calls || calls >= 2 && !reply.closed {
				t.Fatalf("requests=%d, expected=%d, response closed=%v", calls, tc.calls, reply.closed)
			}
		})
	}
}
