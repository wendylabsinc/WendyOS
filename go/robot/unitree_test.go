package robot

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

type fakeUnitreeControl struct {
	mu                   sync.Mutex
	moves, stops, closes int
	fail                 bool
	stopped              chan struct{}
}

func (f *fakeUnitreeControl) Move(context.Context, float64, float64, float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves++
	if f.fail {
		return errors.New("lost ack")
	}
	return nil
}
func (f *fakeUnitreeControl) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	select {
	case f.stopped <- struct{}{}:
	default:
	}
	return nil
}
func (f *fakeUnitreeControl) Close() error    { f.mu.Lock(); defer f.mu.Unlock(); f.closes++; return nil }
func (f *fakeUnitreeControl) Connected() bool { return true }
func newUnitreeControlTest() (*UnitreeController, *fakeUnitreeControl) {
	f := &fakeUnitreeControl{stopped: make(chan struct{}, 10)}
	return &UnitreeController{handle: 1, link: f, lease: 20 * time.Millisecond}, f
}
func TestUnitreeControlLeaseStopsAbandonedMove(t *testing.T) {
	c, f := newUnitreeControlTest()
	defer c.Close(1)
	if err := c.Move(1, .6, 0, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.stopped:
	case <-time.After(time.Second):
		t.Fatal("move did not expire")
	}
}
func TestUnitreeControlStopsOnFailureAndInvalidMotion(t *testing.T) {
	for _, test := range []struct {
		name     string
		velocity float64
		fail     bool
	}{{"failed ack", .6, true}, {"NaN", math.NaN(), false}, {"out of range", 4, false}} {
		t.Run(test.name, func(t *testing.T) {
			c, f := newUnitreeControlTest()
			defer c.Close(1)
			f.fail = test.fail
			if c.Move(1, test.velocity, 0, 0) == nil {
				t.Fatal("expected error")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.stops != 1 {
				t.Fatalf("stops=%d", f.stops)
			}
		})
	}
}
func TestUnitreeControlRejectsStaleHandle(t *testing.T) {
	c, f := newUnitreeControlTest()
	defer c.Close(1)
	if c.Move(2, .6, 0, 0) == nil {
		t.Fatal("stale move accepted")
	}
	if err := c.Close(2); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moves != 0 || f.stops != 0 || f.closes != 0 {
		t.Fatal("stale caller affected current robot")
	}
}
func TestUnitreeControlReleaseCancelsLease(t *testing.T) {
	c, f := newUnitreeControlTest()
	defer c.Close(1)
	if err := c.Move(1, .6, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	<-f.stopped
	select {
	case <-f.stopped:
		t.Fatal("expired lease sent another stop")
	case <-time.After(60 * time.Millisecond):
	}
}
func TestUnitreeControlCloseStopsAndRejectsMoves(t *testing.T) {
	c, f := newUnitreeControlTest()
	if err := c.Close(1); err != nil {
		t.Fatal(err)
	}
	if c.Move(1, .6, 0, 0) == nil {
		t.Fatal("closed control accepted move")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closes != 1 || f.stops != 1 {
		t.Fatalf("close=%d stop=%d", f.closes, f.stops)
	}
}
func TestUnitreeTargetValidation(t *testing.T) {
	for _, address := range []string{"127.0.0.1", "224.0.0.1", "0.0.0.0", "::1", "robot.local", "192.168.1.1:8080"} {
		if ValidateTarget("GO2-123", address) == nil {
			t.Errorf("accepted %s", address)
		}
	}
	if err := ValidateTarget("GO2-123", "192.168.1.20"); err != nil {
		t.Fatal(err)
	}
	if ValidateTarget("", "192.168.1.20") == nil {
		t.Fatal("accepted empty serial")
	}
}
func TestUnitreeShutdownStopsAndClosesRobot(t *testing.T) {
	c, f := newUnitreeControlTest()
	c.Shutdown()
	if !c.closed || c.link != nil {
		t.Fatal("shutdown left controller open")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stops != 1 || f.closes != 1 {
		t.Fatalf("stop=%d close=%d", f.stops, f.closes)
	}
}
