//go:build darwin && !ios

package macinstall

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/provision"
)

func TestReviewIsExclusiveAndSingleUse(t *testing.T) {
	var s Session
	started := make(chan struct{})
	fake := func(context.Context, Request, provision.Config) (View, execute, error) {
		return View{Title: "external", Version: "1"}, func(ctx context.Context, report func(string)) error {
			report("Starting")
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}, nil
	}
	prepare := func() uint64 {
		v, err := s.prepare(t.Context(), Request{Method: "serial"}, fake)
		if err != nil {
			t.Fatal(err)
		}
		return v.Ticket
	}
	old := prepare()
	ticket := prepare()
	if s.Start(old, "ERASE") == nil || s.Start(ticket, "erase") == nil {
		t.Fatal("unapproved start")
	}
	if err := s.Start(ticket, "ERASE"); err != nil {
		t.Fatal(err)
	}
	<-started
	s.Discard(ticket)
	if s.Start(ticket, "ERASE") == nil {
		t.Fatal("duplicate start")
	}
	if _, err := s.prepare(t.Context(), Request{}, fake); err == nil {
		t.Fatal("replaced running job")
	}
	v, err := s.Status(ticket)
	if err != nil || !v.Running || v.Detail != "Starting" {
		t.Fatal(v, err)
	}
	s.Cancel(ticket)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		v, err = s.Status(ticket)
		if !v.Running {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if v.Running || !errors.Is(err, context.Canceled) {
		t.Fatal(v, err)
	}
	if s.Start(ticket, "ERASE") == nil {
		t.Fatal("reused completed ticket")
	}
	ticket = prepare()
	s.expires = time.Now().Add(-time.Second)
	if s.Start(ticket, "ERASE") == nil {
		t.Fatal("started after expiration")
	}
	ticket = prepare()
	s.Discard(ticket)
	if s.Start(ticket, "ERASE") == nil {
		t.Fatal("started after dismissal")
	}
}

func TestRequireAccessBeforeReview(t *testing.T) {
	for _, method := range []string{"sd", "rootfsNVMe", "recoveryNVMe", "recoveryEMMC", "thorRecovery", "edl"} {
		var s Session
		r := Request{Method: method, SSID: "wifi", Password: "test-value"}
		plan := func(_ context.Context, r Request, cfg provision.Config) (View, execute, error) {
			if !r.AcceptOpenAccess || len(cfg.Enrollment) != 0 || len(cfg.OwnerKeys) != 0 {
				t.Fatal("unexpected access configuration")
			}
			return View{Title: "board", Version: "1"}, func(context.Context, func(string)) error { return nil }, nil
		}
		if v, err := s.prepare(t.Context(), r, plan); err == nil || v.Ticket != 0 {
			t.Fatal("issued ticket without access choice", method)
		}
		r.AcceptOpenAccess = true
		if v, err := s.prepare(t.Context(), r, plan); err != nil || v.Ticket == 0 {
			t.Fatal("rejected explicit open access", method, err)
		}
	}
}

func TestHostInputValidation(t *testing.T) {
	for _, r := range []Request{{Method: "sd"}, {Method: "nvme"}, {Method: "rootfsSD"}, {Method: "recoveryNVMe", Target: "/dev/disk7"}, {Method: "unexpected"}} {
		if _, err := options(r); err == nil {
			t.Errorf("accepted %q", r.Method)
		}
	}
	if _, err := configuration(Request{Password: "secret"}); err == nil {
		t.Fatal("password without network")
	}
	for _, r := range []Request{{SSID: "network"}, {OpenNetwork: true}, {SSID: "network", OpenNetwork: true, Password: "test-value"}} {
		if _, err := configuration(r); err == nil {
			t.Fatal("ambiguous network accepted")
		}
	}
	protected, err := configuration(Request{SSID: "network", Password: "test-value"})
	if err != nil || len(protected.WiFi) != 1 || protected.WiFi[0].Password != "test-value" {
		t.Fatal("missing protected network")
	}
	cfg, err := configuration(Request{Name: " unit-1 ", SSID: " network ", OpenNetwork: true})
	if err != nil || cfg.Name != "unit-1" || len(cfg.WiFi) != 1 || cfg.WiFi[0].SSID != "network" {
		t.Fatal(err)
	}
}
