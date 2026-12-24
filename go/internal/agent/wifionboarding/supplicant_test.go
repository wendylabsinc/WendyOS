package wifionboarding_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/wifionboarding"
)

const (
	startDPP = "DPP_AUTH_INIT peer=29 own=11 role=enrollee"
	stopDPP  = "DPP_STOP_LISTEN"
)

// Only inert record numbers, command acknowledgements and status events.
// Nothing opens a control socket or receives a configuration object.
type dppFixture struct {
	*fixture
	reservation wifionboarding.DPPReservation
	events      chan wifionboarding.DPPEvent
	commands    []string
	policy      localmesh.WiFiProvisioningPolicy
}

func newDPPFixture(t *testing.T) *dppFixture {
	f := &dppFixture{fixture: newFixture(t, localmesh.PlatformWendyOS), events: make(chan wifionboarding.DPPEvent, 2)}
	f.reservation = wifionboarding.DPPReservation{
		Target: f.target, RequestID: f.request.ID, Exclusive: true, ReportOnly: true, Own: 11, Peer: 29, Events: f.events,
		Request: func(ctx context.Context, command string) (string, error) {
			if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
				t.Error("missing live command deadline")
			}
			f.commands = append(f.commands, command)
			return "OK\n", nil
		},
	}
	return f
}

func (f *dppFixture) begin(t *testing.T) *localmesh.WiFiProvisioningReview {
	return wifionboarding.BeginWendyOSDPP(t.Context(), &f.policy, f, f.request, f.reservation)
}

func (f *dppFixture) approve(t *testing.T) (*localmesh.WiFiProvisioningReview, localmesh.WiFiProvisioningPrompt) {
	t.Helper()
	r := f.begin(t)
	p, ok := r.Prompt()
	if !ok || p.Recipient != f.target.Recipient || r.EligibleFor(p.Recipient) {
		t.Fatal("missing local prompt")
	}
	r.Decide(p, true)
	if !r.EligibleFor(p.Recipient) || len(f.commands) != 0 || f.calls != 0 {
		t.Fatal("approval must not start DPP")
	}
	return r, p
}

func TestSupplicantSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDPPFixture(t)
		r, p := f.approve(t)
		done := make(chan localmesh.WiFiProvisioningDecision, 1)
		go func() { done <- r.Handoff(p) }()
		synctest.Wait()
		if !slices.Equal(f.commands, []string{startDPP}) || r.Status().Status != "handing_off" {
			t.Fatal("command acknowledgement completed handoff")
		}
		f.events <- wifionboarding.DPPEvent{Initiator: true, Own: 11, Peer: 29}
		synctest.Wait()
		if r.Status().Status != "handing_off" {
			t.Fatal("authentication completed handoff")
		}
		f.events <- wifionboarding.DPPEvent{ConfigReceived: true}
		if got := (<-done).Status; got != "handoff_succeeded" {
			t.Fatal(got)
		}
		if r.Handoff(p).Status != "replayed" || f.begin(t).Status().Status != "replayed" ||
			!slices.Equal(f.commands, []string{startDPP, stopDPP}) || f.calls != 0 {
			t.Fatal("session was not single-use")
		}
	})
}

func TestSupplicantNoStart(t *testing.T) {
	for name, change := range map[string]func(*dppFixture){
		"shared":          func(f *dppFixture) { f.reservation.Exclusive = false },
		"profile_changes": func(f *dppFixture) { f.reservation.ReportOnly = false },
		"other_request":   func(f *dppFixture) { f.reservation.RequestID = uuid.New() },
		"other_recipient": func(f *dppFixture) { f.reservation.Target.Recipient = f.evidence.View.Self },
		"other_session":   func(f *dppFixture) { f.reservation.Target.SessionID = uuid.New() },
		"reused_record":   func(f *dppFixture) { f.reservation.Peer = f.reservation.Own },
		"missing_owner":   func(f *dppFixture) { f.reservation.Request = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDPPFixture(t)
			change(f)
			r := f.begin(t)
			if p, ok := r.Prompt(); ok || r.Handoff(p).Status != "manual_setup" || len(f.commands) != 0 || f.calls != 0 {
				t.Fatal("unbound interface activated")
			}
		})
	}
	f := newDPPFixture(t)
	r := f.begin(t)
	p, _ := r.Prompt()
	r.Decide(p, false)
	if r.Handoff(p).Status != "declined" || len(f.commands) != 0 {
		t.Fatal("decline ignored")
	}
}

func TestSupplicantStopsPendingSession(t *testing.T) {
	for _, end := range []string{"cancelled", "revoked", "expired", "wrong_configurator", "early_receipt", "channel_closed"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newDPPFixture(t)
				r, p := f.approve(t)
				done := make(chan localmesh.WiFiProvisioningDecision, 1)
				go func() { done <- r.Handoff(p) }()
				synctest.Wait()
				want := end
				switch end {
				case "cancelled":
					r.Cancel()
				case "revoked":
					r.Revoke()
				case "expired":
					time.Sleep(time.Minute)
				case "wrong_configurator":
					f.events <- wifionboarding.DPPEvent{Initiator: true, Own: 11, Peer: 30}
					want = "handoff_failed"
				case "early_receipt":
					f.events <- wifionboarding.DPPEvent{ConfigReceived: true}
					want = "handoff_failed"
				case "channel_closed":
					close(f.events)
					want = "handoff_failed"
				}
				if d := <-done; d.Status != want || !slices.Equal(f.commands, []string{startDPP, stopDPP}) {
					t.Fatal("session did not stop", d.Status)
				}
			})
		})
	}
}

func TestSupplicantControlFailure(t *testing.T) {
	for _, reason := range []string{"unsupported", "start_reply_lost", "stop_failed", "stale_event"} {
		t.Run(reason, func(t *testing.T) {
			f := newDPPFixture(t)
			request := f.reservation.Request
			f.reservation.Request = func(ctx context.Context, cmd string) (string, error) {
				reply, err := request(ctx, cmd)
				if cmd == startDPP {
					switch reason {
					case "unsupported":
						return "UNKNOWN COMMAND\n", nil
					case "start_reply_lost":
						return "", errors.New("fixture timeout")
					case "stop_failed":
						f.events <- wifionboarding.DPPEvent{Initiator: true, Own: 11, Peer: 29}
						f.events <- wifionboarding.DPPEvent{ConfigReceived: true}
					}
				} else if reason == "stop_failed" {
					return "FAIL\n", nil
				}
				return reply, err
			}
			want, commands := "handoff_failed", []string{startDPP, stopDPP}
			if reason == "unsupported" {
				want, commands = "manual_setup", []string{startDPP}
			}
			if reason == "stale_event" {
				f.events <- wifionboarding.DPPEvent{ConfigReceived: true}
				commands = nil
			}
			r, p := f.approve(t)
			if got := r.Handoff(p); got.Status != want || !slices.Equal(f.commands, commands) {
				t.Fatal("unexpected control result", got.Status)
			}
		})
	}
}

func TestSupplicantCancelDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDPPFixture(t)
		request := f.reservation.Request
		f.reservation.Request = func(ctx context.Context, cmd string) (string, error) {
			reply, err := request(ctx, cmd)
			if cmd == startDPP {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return reply, err
		}
		r, p := f.approve(t)
		done := make(chan localmesh.WiFiProvisioningDecision, 1)
		go func() { done <- r.Handoff(p) }()
		synctest.Wait()
		r.Cancel()
		if d := <-done; d.Status != "cancelled" || !slices.Equal(f.commands, []string{startDPP, stopDPP}) {
			t.Fatal("uncertain start was not stopped", d.Status)
		}
	})
}
