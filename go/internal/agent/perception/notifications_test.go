package perception

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func heatRule() NotificationRule {
	channel := observation("thermometer", "temperature", 0, Number(0)).Channel
	threshold := 25.
	return NotificationRule{ID: "heat", Title: "Room too warm", Channel: &channel, Condition: "above", Threshold: &threshold, Unit: "Cel", DwellMS: 2000, RecoveryMS: 2000, CooldownMS: 10000}
}
func heat(t *testing.T, s *Store, n int, v float64, uncertain bool) {
	t.Helper()
	o := observation("thermometer", "temperature", n, Number(v))
	o.Unit = "Cel"
	o.Uncertain = uncertain
	ingest(t, s, o)
	if err := s.Tick(o.At); err != nil {
		t.Fatal(err)
	}
}
func alertRows(t *testing.T, s *Store) []Notification {
	t.Helper()
	out, err := s.Notifications(100, "physical")
	if err != nil {
		t.Fatal(err)
	}
	return out["notifications"].([]Notification)
}

func TestNotificationDwellRecoveryUnknownAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	rule := heatRule()
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	heat(t, s, 0, 30, false)
	heat(t, s, 1, 20, false)
	if len(alertRows(t, s)) != 0 {
		t.Fatal("transient caused alert")
	}
	for n := 2; n <= 5; n++ {
		heat(t, s, n, 30, false)
	}
	rows := alertRows(t, s)
	if len(rows) != 1 || rows[0].Kind != "opened" || rows[0].Delivery != "local" {
		t.Fatalf("opening not deduplicated %+v", rows)
	}
	opening := rows[0].ID
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	for n := 6; n <= 8; n++ {
		heat(t, s, n, 20, true)
	}
	if len(alertRows(t, s)) != 1 {
		t.Fatal("uncertain readings resolved incident")
	}
	for n := 9; n <= 11; n++ {
		heat(t, s, n, 20, false)
	}
	rows = alertRows(t, s)
	if len(rows) != 2 || rows[0].Kind != "recovered" || rows[0].IncidentID != opening {
		t.Fatalf("recovery lost incident identity %+v", rows)
	}
	for n := 12; n <= 13; n++ {
		heat(t, s, n, 30, false)
	}
	if len(alertRows(t, s)) != 2 {
		t.Fatal("cooldown bypassed")
	}
	heat(t, s, 14, 30, false)
	if len(alertRows(t, s)) != 3 {
		t.Fatal("persistent next incident lost")
	}
}

func TestNotificationGapsAndWrongUnitsCannotSatisfyDwell(t *testing.T) {
	s := openTest(t, DefaultLimits())
	if err := s.ConfigureNotifications([]NotificationRule{heatRule()}); err != nil {
		t.Fatal(err)
	}
	heat(t, s, 0, 30, false)
	heat(t, s, 1, 30, false)
	heat(t, s, 10, 30, false)
	heat(t, s, 11, 30, false)
	if len(alertRows(t, s)) != 0 {
		t.Fatal("gap silently satisfied dwell")
	}
	o := observation("thermometer", "temperature", 12, Number(86))
	o.Unit = "degF"
	ingest(t, s, o)
	if err := s.Tick(o.At); err != nil {
		t.Fatal(err)
	}
	if len(alertRows(t, s)) != 0 {
		t.Fatal("unit mismatch satisfied dwell")
	}
	for n := 13; n <= 15; n++ {
		heat(t, s, n, 30, false)
	}
	if len(alertRows(t, s)) != 1 {
		t.Fatal("covered interval did not open incident")
	}
}

func TestNotificationDwellIncludesReadingsBetweenTicks(t *testing.T) {
	s := openTest(t, DefaultLimits())
	rule := heatRule()
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	heat(t, s, 0, 30, false)
	for i, offset := range []time.Duration{time.Second, 1100 * time.Millisecond, 2 * time.Second} {
		o := observation("thermometer", "temperature", i+1, Number(30))
		o.Unit = "Cel"
		o.At = start.Add(offset)
		if i == 0 {
			o.Value = Number(20)
		}
		ingest(t, s, o)
	}
	if err := s.Tick(start.Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(alertRows(t, s)) != 0 {
		t.Fatal("a normal reading between ticks did not reset dwell")
	}
}

type captureNotification struct {
	sent    []Notification
	fail    bool
	outcome string
}

func (c *captureNotification) Send(_ context.Context, n Notification) (string, error) {
	c.sent = append(c.sent, n)
	if c.fail {
		return "", errors.New("ambiguous acknowledgement")
	}
	return c.outcome, nil
}

func TestNotificationAmbiguousRetryDoesNotInventDelivery(t *testing.T) {
	s := openTest(t, DefaultLimits())
	rule := heatRule()
	rule.UserIDs = []string{"test-user"}
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 3; n++ {
		heat(t, s, n, 30, false)
	}
	sender := &captureNotification{fail: true}
	if _, err := s.DeliverNotification(context.Background(), sender, start.Add(3*time.Second)); err == nil {
		t.Fatal("ambiguous send reported success")
	}
	sender.fail = false
	sender.outcome = "unconfirmed"
	if _, err := s.DeliverNotification(context.Background(), sender, start.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 2 || sender.sent[0].ID != sender.sent[1].ID || sender.sent[0].Body != sender.sent[1].Body {
		t.Fatal("retry changed notification identity or body")
	}
	for n := 7; n < 10; n++ {
		if _, err := s.DeliverNotification(context.Background(), sender, start.Add(time.Duration(n)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	rows := alertRows(t, s)
	if len(sender.sent) != 2 || rows[0].Delivery != "unconfirmed" {
		t.Fatal("AlreadyExists retried or claimed push delivery")
	}
}

func TestNotificationRecipientChangeCancelsPending(t *testing.T) {
	s := openTest(t, DefaultLimits())
	rule := heatRule()
	rule.UserIDs = []string{"old"}
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 3; n++ {
		heat(t, s, n, 30, false)
	}
	rule.UserIDs = []string{"new"}
	if err := s.ConfigureNotifications([]NotificationRule{rule}); err != nil {
		t.Fatal(err)
	}
	sender := &captureNotification{outcome: "accepted"}
	if _, err := s.DeliverNotification(context.Background(), sender, start.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 0 || alertRows(t, s)[0].Delivery != "cancelled" {
		t.Fatal("old notification sent after changing recipients")
	}
}
