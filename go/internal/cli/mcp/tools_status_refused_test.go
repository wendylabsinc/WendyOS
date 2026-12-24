package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// WDY-4630 B02: wendy_status judged the sign-in by certificate dates alone
// and the connection by a retained object, so it kept recommending a
// deployment after Wendy Cloud had refused the session.

var errCloudRefused = status.Error(codes.Unauthenticated, "token rejected")

// A session Cloud refused is not signed in, whatever its certificate says.
func TestWendyStatus_RefusedSessionIsNotLoggedIn(t *testing.T) {
	cfg := authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour)))
	s := New(cfg, nil)
	if out := statusOf(t, s); out["auth"] != "logged_in" {
		t.Fatalf("auth = %v before any refusal", out["auth"])
	}

	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)

	out := statusOf(t, s)
	if out["auth"] != "expired" {
		t.Fatalf("auth = %v after Cloud refused the session, want expired", out["auth"])
	}
	next := out["suggested_next_step"].(string)
	if !strings.Contains(next, "auth_login") || !strings.Contains(next, "refused") {
		t.Fatalf("next step does not say Cloud refused the session and point at auth_login: %s", next)
	}
}

// Only a refusal counts. An unreachable Cloud says nothing about the session.
func TestWendyStatus_UnreachableCloudLeavesSessionLoggedIn(t *testing.T) {
	cfg := authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour)))
	s := New(cfg, nil)
	s.recordCloudOutcome(&cfg.Auth[0], status.Error(codes.Unavailable, "connection refused"))
	if out := statusOf(t, s); out["auth"] != "logged_in" {
		t.Fatalf("auth = %v after an unreachable Cloud, want logged_in", out["auth"])
	}
}

// The refusal ends when the session is replaced by a sign-in or renewal, or
// when Cloud accepts it again.
func TestWendyStatus_RefusalEndsWithNewCertificateOrAcceptance(t *testing.T) {
	old := authTestCertPEM(t, time.Now().Add(24*time.Hour))
	cfg := authConfigWith(old)
	s := New(cfg, nil)
	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)

	s.recordCloudOutcome(&cfg.Auth[0], nil)
	if out := statusOf(t, s); out["auth"] != "logged_in" {
		t.Fatalf("auth = %v after Cloud accepted the session again, want logged_in", out["auth"])
	}

	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)
	prev := reloadConfigFn
	reloadConfigFn = func() (*config.Config, error) {
		return authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour))), nil
	}
	t.Cleanup(func() { reloadConfigFn = prev })
	if out := statusOf(t, s); out["auth"] != "logged_in" {
		t.Fatalf("auth = %v after a new sign-in replaced the refused certificate, want logged_in", out["auth"])
	}
}

// One refused session does not sign the others out.
func TestWendyStatus_RefusalIsPerSession(t *testing.T) {
	cfg := authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour)), authTestCertPEM(t, time.Now().Add(24*time.Hour)))
	s := New(cfg, nil)
	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)
	if out := statusOf(t, s); out["auth"] != "logged_in" {
		t.Fatalf("auth = %v with one refused and one accepted session, want logged_in", out["auth"])
	}
}

// A sign-in that failed stays visible while the saved sessions are the ones it
// was meant to replace; a certificate that merely has not expired hid it.
func TestWendyStatus_FailedLoginReportedBesideUnexpiredCertificate(t *testing.T) {
	stubLoginBrowser(t, false)
	starter := &fakeStarter{}
	s := New(authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour))), nil)
	s.SetLoginStarter(starter.start)
	callAuthLogin(t, s, context.Background())
	starter.sessions[0].finish(errors.New("timed out after 5m0s: no browser finished the sign-in"))

	out := statusOf(t, s)
	if msg, _ := out["auth_login_error"].(string); !strings.Contains(msg, "timed out") {
		t.Fatalf("auth_login_error = %v, want the failed sign-in", out["auth_login_error"])
	}
	if next := out["suggested_next_step"].(string); !strings.Contains(next, "auth_login") {
		t.Fatalf("next step does not mention the failed sign-in: %s", next)
	}

	// A sign-in elsewhere replaces the session; the old failure no longer applies.
	prev := reloadConfigFn
	reloadConfigFn = func() (*config.Config, error) {
		return authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour))), nil
	}
	t.Cleanup(func() { reloadConfigFn = prev })
	out = statusOf(t, s)
	if _, ok := out["auth_login_error"]; ok || out["auth"] != "logged_in" {
		t.Fatalf("auth = %v, auth_login_error = %v after a later sign-in", out["auth"], out["auth_login_error"])
	}
}

// A Cloud connection whose session Cloud refused must not be offered for a
// deployment: run starts a new CLI process that has to open its own session.
func TestWendyStatus_CloudConnectionWithRefusedSessionDoesNotSuggestRun(t *testing.T) {
	cfg := authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour)))
	s := New(cfg, nil)
	s.setConnection(&grpcclient.AgentConnection{Host: "woof"}, "cloud", commandTarget{Device: "woof", Transport: "cloud"})
	if next := statusOf(t, s)["suggested_next_step"].(string); !strings.Contains(next, "Use run") {
		t.Fatalf("a healthy Cloud connection should suggest run: %s", next)
	}

	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)

	out := statusOf(t, s)
	next := out["suggested_next_step"].(string)
	if strings.Contains(next, "Use run") || !strings.Contains(next, "auth_login") {
		t.Fatalf("next step still recommends a deployment after Cloud refused the session: %s", next)
	}
	if out["auth"] != "expired" {
		t.Fatalf("auth = %v, want expired", out["auth"])
	}
}

// A direct connection does not depend on the Cloud session.
func TestWendyStatus_DirectConnectionUnaffectedByRefusedSession(t *testing.T) {
	cfg := authConfigWith(authTestCertPEM(t, time.Now().Add(24*time.Hour)))
	s := New(cfg, nil)
	s.SetConn(&grpcclient.AgentConnection{Host: "woof.local", Addr: "woof.local:50051"})
	s.recordCloudOutcome(&cfg.Auth[0], errCloudRefused)
	out := statusOf(t, s)
	if out["connected"] != true || !strings.Contains(out["suggested_next_step"].(string), "Use run") {
		t.Fatalf("direct connection status changed: %v", out)
	}
}

// A connection object whose channel can no longer reach the device is not a
// connection to recommend a deployment on.
func TestWendyStatus_LostConnectionIsNotConnected(t *testing.T) {
	// Nothing listens on port 1: the first connection attempt is refused.
	conn, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.Connect()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for state := conn.GetState(); state != connectivity.TransientFailure; state = conn.GetState() {
		if !conn.WaitForStateChange(ctx, state) {
			t.Fatalf("channel never failed; state %s", state)
		}
	}

	s := New(&config.Config{}, nil)
	s.setConnection(&grpcclient.AgentConnection{Conn: conn, Host: "woof.local"}, "direct", commandTarget{Device: "woof.local:50051", Transport: "direct"})
	out := statusOf(t, s)
	if out["connected"] != false {
		t.Fatalf("connected = %v for a channel in %s", out["connected"], conn.GetState())
	}
	next := out["suggested_next_step"].(string)
	if strings.Contains(next, "Use run") || !strings.Contains(next, "device_connect") {
		t.Fatalf("next step recommends a deployment on a lost connection: %s", next)
	}
	if out["device"] != "woof.local" || out["connection_type"] != "direct" {
		t.Fatalf("lost connection no longer names its device: %v", out)
	}
}
