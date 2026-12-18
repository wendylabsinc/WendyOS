// Package clockskew holds the one allowance for judging a time that another
// machine wrote with its own clock.
package clockskew

import (
	"fmt"
	"time"
)

// Allowance is how far another machine's clock may be off from this one's, in
// either direction, wherever this code judges an issued-at, not-before or
// expiry that machine wrote (WDY-4643).
const Allowance = 60 * time.Second

// Error is a refusal that a wrong clock can cause. It names both times.
type Error struct {
	What    string    // the time judged, e.g. "Cloud grant issued-at"
	Theirs  time.Time // as the other machine wrote it
	Ours    time.Time // the clock it is judged against
	Expired bool      // Theirs is an expiry that has passed, not a start still ahead
	Ref     string    // names Ours; empty means this machine's clock
}

func (e *Error) Error() string {
	at := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	ref := e.Ref
	if ref == "" {
		ref = "this machine's clock"
	}
	if e.Expired {
		return fmt.Sprintf("%s %s passed %s ago by %s (%s): it has expired, or one of the two clocks is off by more than %s",
			e.What, at(e.Theirs), e.Ours.Sub(e.Theirs).Round(time.Second), ref, at(e.Ours), Allowance)
	}
	return fmt.Sprintf("%s %s is %s ahead of %s (%s): one of the two clocks is off by more than %s",
		e.What, at(e.Theirs), e.Theirs.Sub(e.Ours).Round(time.Second), ref, at(e.Ours), Allowance)
}

// NotBefore refuses a start (issued-at, not-before) that is more than Allowance
// ahead of now.
func NotBefore(what string, start, now time.Time) error {
	if start.After(now.Add(Allowance)) {
		return &Error{What: what, Theirs: start, Ours: now}
	}
	return nil
}

// NotAfter refuses an expiry that passed more than Allowance before now.
func NotAfter(what string, expiry, now time.Time) error {
	if !now.Before(expiry.Add(Allowance)) {
		return &Error{What: what, Theirs: expiry, Ours: now, Expired: true}
	}
	return nil
}

// Window applies NotBefore to start and NotAfter to expiry.
func Window(what string, start, expiry, now time.Time) error {
	if err := NotBefore(what+" start", start, now); err != nil {
		return err
	}
	return NotAfter(what+" expiry", expiry, now)
}

// Passed reports whether an expiry another machine wrote has passed by now,
// Allowance included.
func Passed(expiry, now time.Time) bool { return NotAfter("", expiry, now) != nil }
