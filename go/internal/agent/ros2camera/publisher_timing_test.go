package ros2camera

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

func TestManagerSparseBackupWithTwoSilentArrivals(t *testing.T) {
	for _, tc := range []struct {
		name              string
		running, together bool
		phase             time.Duration
	}{
		{"opening", false, false, 1250 * time.Millisecond},
		{"playing", true, false, 1250 * time.Millisecond},
		{"earlier", false, false, time.Second},
		{"later", true, false, 1400 * time.Millisecond},
		{"announced together", false, true, 1450 * time.Millisecond},
		{"announced together while playing", true, true, 1450 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live, b, c := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
				f := newPublisherFixture(t, old)
				f.frame = compressedSample(testJPEG(t, 640, 480))
				f.announce(old, live)
				view := f.open(t.Context())
				join := 10 * time.Second
				if tc.together {
					join = 11 * time.Second
				}
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					join = 6 * time.Second
				}
				before := f.writer.frames
				time.Sleep(join - time.Second)
				if !tc.together {
					f.announce(old, live, b)
				}
				time.Sleep(time.Second)
				f.announce(old, live, b, c)
				// The first packet can arrive while the writer is not
				// subscribed. Its activity should keep the next turn open
				// long enough for the next picture two seconds later.
				time.Sleep(tc.phase)
				f.publish(live, f.frame)
				if f.writer.frames == before {
					time.Sleep(2 * time.Second)
					f.publish(live, f.frame)
				}
				if !tc.running {
					defer f.requireView(t, view)()
				}
				f.checkSubscriptions(t, live)
				if f.writer.frames != before+1 {
					t.Fatal("missed both pictures from the only active backup")
				}
			})
		})
	}
}

func TestManagerOpensSparseBackupBeforeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		writers, live int
		phase, period time.Duration
		activity      bool
	}{
		{"single backup just after startup", 2, 2, 3100 * time.Millisecond, 12 * time.Second, false},
		{"second backup", 3, 3, 100 * time.Millisecond, 4 * time.Second, false},
		{"second backup different phase", 3, 3, 3750 * time.Millisecond, 4 * time.Second, false},
		{"first backup", 3, 2, 750 * time.Millisecond, 5 * time.Second, false},
		{"many silent writers", 50, 50, 100 * time.Millisecond, 100 * time.Millisecond, false},
		{"traffic before rotation", 5, 2, 2500 * time.Millisecond, 4 * time.Second, true},
		{"traffic during rotation", 5, 5, 3500 * time.Millisecond, 4 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				writers := make([]rtps.Endpoint, tc.writers)
				for i := range writers {
					writers[i] = imagePublisher(byte(i + 1))
				}
				live := writers[tc.live-1]
				f := newPublisherFixture(t, writers[0])
				f.hideActivity = !tc.activity
				f.announce(writers...)
				view := f.open(t.Context())
				start := time.Now()
				// Short, disjoint probes can miss every frame when traffic
				// is invisible until the subscription starts.
				for at := tc.phase; at < firstFrameTimeout; at += tc.period {
					time.Sleep(at - time.Since(start))
					f.publish(live, f.frame)
					if len(view) != 0 {
						break
					}
				}
				defer f.requireView(t, view)()
				f.checkSubscriptions(t, live)
			})
		})
	}
}

func TestManagerRestoresSlowViewBeforeIdleTimeout(t *testing.T) {
	// Native JPEG capture stops polling after ten seconds without a frame.
	const idle = 10 * time.Second
	for _, tc := range []struct {
		name                  string
		gap, phase, period    time.Duration
		extraSilent, activity bool
	}{
		{"single backup", 5 * time.Second, 200 * time.Millisecond, 500 * time.Millisecond, false, false},
		{"silent first backup", 5 * time.Second, 200 * time.Millisecond, 500 * time.Millisecond, true, false},
		{"late in frame period", 6 * time.Second, 490 * time.Millisecond, 500 * time.Millisecond, true, false},
		{"very slow original", 8 * time.Second, 350 * time.Millisecond, 500 * time.Millisecond, true, false},
		{"sparse replacement", 5 * time.Second, time.Second, 4 * time.Second, true, true},
		{"stale traffic", 5 * time.Second, 7100 * time.Millisecond, 500 * time.Millisecond, true, true},
		{"stale traffic after long gap", 8 * time.Second, 7020 * time.Millisecond, 500 * time.Millisecond, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live := imagePublisher(1), imagePublisher(3)
				f := newPublisherFixture(t, old)
				f.hideActivity = !tc.activity
				view := f.open(t.Context())
				f.publish(old, f.frame)
				defer f.requireView(t, view)()
				time.Sleep(tc.gap)
				f.publish(old, f.frame)
				start := time.Now()
				if tc.extraSilent {
					f.announce(old, imagePublisher(2), live)
				} else {
					f.announce(old, live)
				}
				if tc.phase > time.Second {
					// Before the real replacement starts, a single packet
					// from a stale writer can give it the first turn.
					time.Sleep(time.Second)
					f.publish(imagePublisher(2), f.frame)
				}
				for at := tc.phase; at < idle; at += tc.period {
					time.Sleep(at - time.Since(start))
					f.publish(live, f.frame)
					if f.writer.frames == 3 {
						f.checkSubscriptions(t, live)
						return
					}
				}
				t.Fatal("no replacement frame before JPEG capture expires")
			})
		})
	}
}

func TestManagerKeepsSlowOriginal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		measured bool
		gap      time.Duration
	}{
		{"waiting for second frame", false, 6 * time.Second},
		{"known cadence", true, 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, backup := imagePublisher(1), imagePublisher(2)
				f := newPublisherFixture(t, old)
				view := f.open(t.Context())
				f.publish(old, f.frame)
				defer f.requireView(t, view)()
				if tc.measured {
					time.Sleep(tc.gap)
					f.publish(old, f.frame)
				}
				f.announce(old, backup)
				time.Sleep(tc.gap - 500*time.Millisecond)
				f.publish(backup, f.frame)
				time.Sleep(500 * time.Millisecond)
				f.publish(old, f.frame)
				f.checkSubscriptions(t, old)
			})
		})
	}
}

func TestManagerShortensProbeWhenNewWriterAppears(t *testing.T) {
	for _, at := range []time.Duration{8 * time.Second, 9100 * time.Millisecond, 13 * time.Second} {
		t.Run(at.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, a, b, live := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
				f := newPublisherFixture(t, old)
				f.announce(old, a, b)
				start := time.Now()
				view := f.open(t.Context())
				// The second silent writer originally owns the entire
				// remainder of the opening window, from 9 to 15 seconds.
				time.Sleep(at)
				f.announce(old, a, b, live)
				for time.Since(start) < firstFrameTimeout && len(view) == 0 {
					f.publish(live, f.frame)
					time.Sleep(100 * time.Millisecond)
				}
				defer f.requireView(t, view)()
				f.checkSubscriptions(t, live)
			})
		})
	}
}

func (f *publisherFixture) streamBeforeSilence(t *testing.T, old rtps.Endpoint, view <-chan publisherView) func() {
	t.Helper()
	f.publish(old, f.frame)
	release := f.requireView(t, view)
	for range 40 {
		time.Sleep(100 * time.Millisecond)
		f.publish(old, f.frame)
	}
	return release
}

func TestManagerTriesEveryBackupDespiteStaleTraffic(t *testing.T) {
	for _, tc := range []struct {
		name            string
		running, late   bool
		staleAt, liveAt time.Duration
	}{
		{"opening", false, false, 4 * time.Second, 7100 * time.Millisecond},
		{"writer added during opening", false, true, 7 * time.Second, 8900 * time.Millisecond},
		{"watching", true, false, 4 * time.Second, 5400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, a, b, live, stale := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4), imagePublisher(5)
				f := newPublisherFixture(t, old)
				view := f.open(t.Context())
				deadline := firstFrameTimeout
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					deadline = writerIdleLimit
				}
				if tc.late {
					f.announce(old, a, b, stale)
				} else {
					f.announce(old, a, live, stale)
				}
				start, before := time.Now(), f.writer.frames
				if tc.late {
					time.Sleep(4 * time.Second)
					f.announce(old, a, b, live, stale)
				}
				// A single packet gives the last writer an early turn. The
				// first silent writer must not get a second turn ahead of live.
				time.Sleep(tc.staleAt - time.Since(start))
				f.publish(stale, f.frame)
				for at := tc.liveAt; at < deadline; at += 100 * time.Millisecond {
					time.Sleep(at - time.Since(start))
					f.publish(live, f.frame)
					if f.writer.frames > before {
						if !tc.running {
							defer f.requireView(t, view)()
						}
						f.checkSubscriptions(t, live)
						return
					}
				}
				t.Fatalf("no replacement frame before %s", deadline)
			})
		})
	}
}

// A writer can begin sending after its listening window without a new
// discovery announcement. Keep a sparse last writer's turn on a lone hint.
func TestManagerRechecksTrafficBeforeViewerDeadline(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		running, singlePacket, multiple bool
		writers                         int
		start, interval                 time.Duration
	}{
		{"opens", false, false, false, 3, 9100 * time.Millisecond, 100 * time.Millisecond},
		{"resumes", true, false, false, 3, 6600 * time.Millisecond, 100 * time.Millisecond},
		{"two writers open", false, false, true, 4, 11100 * time.Millisecond, 100 * time.Millisecond},
		{"two writers resume", true, false, true, 4, 7800 * time.Millisecond, 100 * time.Millisecond},
		{"many silent writers", false, false, false, 50, 7200 * time.Millisecond, 100 * time.Millisecond},
		{"slow sender between turns", false, false, false, 8, 7400 * time.Millisecond, time.Second},
		{"slow sender during playback", true, false, false, 5, 5600 * time.Millisecond, time.Second},
		{"two pictures before open deadline", false, false, false, 3, 11100 * time.Millisecond, 2 * time.Second},
		{"two pictures before idle deadline", true, false, false, 3, 6600 * time.Millisecond, 2 * time.Second},
		{"packet on activity check while opening", false, false, false, 3, 13500 * time.Millisecond, time.Second},
		{"packet on rotation during playback", true, false, false, 3, 6500 * time.Millisecond, 2 * time.Second},
		{"three backups before open deadline", false, false, false, 4, 11100 * time.Millisecond, 2 * time.Second},
		{"three backups before idle deadline", true, false, false, 4, 7800 * time.Millisecond, 2 * time.Second},
		{"several backups before open deadline", false, false, false, 7, 11100 * time.Millisecond, 2 * time.Second},
		{"several backups before idle deadline", true, false, false, 7, 7800 * time.Millisecond, 2 * time.Second},
		{"many backups before open deadline", false, false, false, 50, 11100 * time.Millisecond, 2 * time.Second},
		{"slow stream", false, false, false, 3, 9100 * time.Millisecond, time.Second},
		{"returning writer leaves third backup eligible", false, true, false, 4, 11100 * time.Millisecond, 100 * time.Millisecond},
		{"one packet leaves sparse writer subscribed", false, true, false, 3, 9100 * time.Millisecond, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, first, other := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				last := imagePublisher(byte(tc.writers))
				f := newPublisherFixture(t, old)
				// Reverse discovery order to check ties between active writers.
				endpoints := []rtps.Endpoint{old}
				for i := tc.writers; i >= 2; i-- {
					endpoints = append(endpoints, imagePublisher(byte(i)))
				}
				f.announce(endpoints...)
				view := f.open(t.Context())
				deadline := firstFrameTimeout
				if tc.running {
					defer f.streamBeforeSilence(t, old, view)()
					deadline = writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				time.Sleep(tc.start)
				if tc.writers <= 4 {
					// Drain any timer first. A packet arriving just after the
					// check can still have exactly the same timestamp.
					f.checkSubscriptions(t, old, last)
				}
				live := first
				if tc.singlePacket {
					f.publish(first, f.frame)
					time.Sleep(deadline - time.Since(start) - 100*time.Millisecond)
					// The first reader may return, but must not take
					// the second reader's slot on a single packet.
					f.checkSubscriptions(t, old, last, first)
					live = last
				}
				for time.Since(start) < deadline && f.writer.frames == before {
					if tc.multiple {
						f.publish(other, f.frame)
					}
					f.publish(live, f.frame)
					if f.writer.frames == before {
						time.Sleep(tc.interval)
					}
				}
				if f.writer.frames == before {
					t.Fatalf("no frame by %s", deadline)
				}
				if !tc.running {
					defer f.requireView(t, view)()
				}
				f.checkSubscriptions(t, live)
			})
		})
	}
}

func TestManagerSeesPacketWhileSnapshotReturns(t *testing.T) {
	for _, initial := range []bool{true, false} {
		name := "recheck"
		if initial {
			name = "initial"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, first, last := imagePublisher(1), imagePublisher(2), imagePublisher(3)
				f := newPublisherFixture(t, old)
				f.announce(old, first, last)
				view := f.open(t.Context())
				live := first
				if initial {
					live = last
				} else {
					time.Sleep(13 * time.Second)
					f.checkSubscriptions(t, old, last)
				}
				// A picture arrives after the endpoint copy, before the
				// caller resumes. The backup is not subscribed yet.
				f.lease.mu.Lock()
				f.lease.afterSnapshot = func() {
					time.Sleep(time.Millisecond)
					f.publish(live, f.frame)
					time.Sleep(time.Millisecond)
				}
				f.lease.mu.Unlock()
				if initial {
					// The first trial requires a second packet for confirmation.
					time.Sleep(4600 * time.Millisecond)
					f.publish(live, f.frame)
					time.Sleep(400 * time.Millisecond)
				} else {
					time.Sleep(1500 * time.Millisecond)
				}
				f.publish(live, f.frame)
				defer f.requireView(t, view)()
				f.checkSubscriptions(t, live)
			})
		})
	}
}

func TestManagerDoesNotCountOnePacketTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, live, stale := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		f.announce(old, live, stale)
		view := f.open(t.Context())
		time.Sleep(writerSilence + writerProbe - time.Nanosecond)
		f.checkSubscriptions(t, old, live)

		// Hold the snapshot lock for the final tick to put a packet from
		// the stale writer just before the check at the same instant.
		f.lease.mu.Lock()
		time.Sleep(time.Nanosecond)
		f.lease.endpoints[2].LastData = time.Now()
		f.lease.mu.Unlock()
		synctest.Wait()

		// The next check must not confirm activity from the same packet
		// and cut short the only chance to receive this picture.
		time.Sleep(500 * time.Millisecond)
		f.publish(live, f.frame)
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, live)
	})
}

func TestManagerRejectedTrafficCannotCutShortAnotherProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, broken, live := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		f.announce(old, broken, live)
		view := f.open(t.Context())
		for range 74 {
			time.Sleep(100 * time.Millisecond)
			f.publish(broken, []byte("bad CDR"))
		}
		f.checkSubscriptions(t, old, live)
		f.publish(live, f.frame)
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, live)
	})
}

func TestManagerResumesDisplacedWriterAfterShortBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, live, burst := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		f.announce(old, live, burst)
		view := f.open(t.Context())
		for i := 1; i < 150 && len(view) == 0; i++ {
			time.Sleep(100 * time.Millisecond)
			if i >= 31 && i <= 46 {
				f.publish(burst, f.frame)
			}
			if i >= 70 {
				f.publish(live, f.frame)
			}
		}
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, live)
	})
}

func (f *publisherFixture) checkTrialLimit(t *testing.T) {
	t.Helper()
	synctest.Wait()
	f.lease.mu.Lock()
	defer f.lease.mu.Unlock()
	if n := len(f.lease.subs); n > 3 {
		t.Fatalf("got %d subscriptions, want original and at most two trials", n)
	}
}

func TestManagerRecoversWithCompetingPackets(t *testing.T) {
	// One backup sends a single packet. Another sends three good pictures.
	// Their first packets can appear in the same or adjacent snapshots.
	jpeg := testJPEG(t, 16, 12)
	sample := compressedSample(jpeg)
	stale := compressedSample(jpeg[:len(jpeg)-2])
	for _, tc := range []struct {
		name                 string
		playing              bool
		writers, stale, live byte
		first, lead          time.Duration
	}{
		{"opening alone", false, 4, 0, 3, 12 * time.Second, 0},
		{"opening together", false, 4, 2, 3, 12 * time.Second, 0},
		{"opening early burst", false, 4, 2, 3, 11550 * time.Millisecond, 0},
		{"opening fresher sample", false, 4, 2, 3, 11010 * time.Millisecond, 0},
		{"opening across polls", false, 4, 2, 3, 12510 * time.Millisecond, 180 * time.Millisecond},
		{"opening across polls reversed", false, 4, 3, 2, 12510 * time.Millisecond, 180 * time.Millisecond},
		{"opening stale first", false, 4, 2, 3, 12 * time.Second, 100 * time.Millisecond},
		{"opening live first", false, 4, 2, 3, 12 * time.Second, -100 * time.Millisecond},
		{"opening reversed IDs", false, 4, 3, 2, 12 * time.Second, 100 * time.Millisecond},
		{"opening delayed competitor", false, 6, 5, 4, 12250 * time.Millisecond, -180 * time.Millisecond},
		{"playing through rotation", true, 15, 14, 2, 7940 * time.Millisecond, 700 * time.Millisecond},
		{"playing alone", true, 4, 0, 3, 7900 * time.Millisecond, 0},
		{"playing together", true, 4, 2, 3, 7900 * time.Millisecond, 0},
		{"playing stale first", true, 4, 2, 3, 7900 * time.Millisecond, 100 * time.Millisecond},
		{"playing reversed IDs", true, 4, 3, 2, 7900 * time.Millisecond, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old := imagePublisher(1)
				f := newPublisherFixture(t, old)
				endpoints := []rtps.Endpoint{old}
				for id := tc.writers; id > 1; id-- {
					endpoints = append(endpoints, imagePublisher(id))
				}
				f.announce(endpoints...)
				view := f.open(t.Context())
				first, deadline := tc.first, firstFrameTimeout
				if tc.playing {
					defer f.streamBeforeSilence(t, old, view)()
					deadline = writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				send := func(at time.Duration, id byte, payload []byte) {
					time.Sleep(at - time.Since(start))
					f.checkTrialLimit(t)
					f.publish(imagePublisher(id), payload)
				}
				if tc.stale != 0 && tc.lead >= 0 {
					send(first-tc.lead, tc.stale, stale)
				}
				for at := first; at < first+3*time.Second && f.writer.frames == before; at += time.Second {
					send(at, tc.live, sample)
					if at == first && tc.lead < 0 {
						send(first-tc.lead, tc.stale, stale)
					}
				}
				if !tc.playing {
					defer f.requireView(t, view)()
				}
				if f.writer.frames != before+1 || !bytes.Equal(f.writer.data, jpeg) {
					t.Fatalf("did not receive the live publisher's JPEG before %s", deadline)
				}
				f.checkSubscriptions(t, imagePublisher(tc.live))
			})
		})
	}
}

func TestManagerRejectedCompetitorYieldsToLiveCamera(t *testing.T) {
	// Do not let a damaged publisher reclaim the slot immediately, but
	// give it another chance if it starts sending good pictures again.
	jpeg := testJPEG(t, 16, 12)
	good, broken := compressedSample(jpeg), compressedSample(jpeg[:len(jpeg)-2])
	for _, tc := range []struct {
		name              string
		playing, recovers bool
		first, period     time.Duration
	}{
		{"opening", false, false, 12210 * time.Millisecond, time.Second},
		{"playing", true, false, 8420 * time.Millisecond, 100 * time.Millisecond},
		{"opening slow recovered sender", false, true, 12210 * time.Millisecond, time.Second},
		{"opening recovered sender", false, true, 12300 * time.Millisecond, 100 * time.Millisecond},
		{"playing recovered sender", true, true, 8500 * time.Millisecond, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, damaged, live := imagePublisher(1), imagePublisher(3), imagePublisher(4)
				f := newPublisherFixture(t, old)
				if tc.recovers {
					live = imagePublisher(2)
					f.announce(old, live, damaged, imagePublisher(4))
				} else {
					f.announce(imagePublisher(5), damaged, old, live, imagePublisher(2))
				}
				view := f.open(t.Context())
				deadline := firstFrameTimeout
				if tc.playing {
					defer f.streamBeforeSilence(t, old, view)()
					deadline = writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				for at := tc.first; at < deadline && f.writer.frames == before; at += 100 * time.Millisecond {
					time.Sleep(at - time.Since(start))
					f.checkTrialLimit(t)
					if !tc.recovers || at == tc.first {
						f.publish(damaged, broken)
					}
					if tc.recovers && at < tc.first+700*time.Millisecond {
						f.publish(live, broken)
						continue
					}
					if (at-tc.first)%tc.period == 0 {
						f.publish(live, good)
					}
				}
				if !tc.playing {
					defer f.requireView(t, view)()
				}
				if f.writer.frames != before+1 || !bytes.Equal(f.writer.data, jpeg) {
					t.Fatalf("no valid replacement picture before %s", deadline)
				}
				f.checkSubscriptions(t, live)
			})
		})
	}
}

// If the sole remaining trial is rejected, the normal backoff can
// extend past the viewer deadline. Exercise both an already active
// source and one that starts after the next reader is selected.
func TestManagerLastRejectedTrialLeavesRoomForLiveCamera(t *testing.T) {
	jpeg := testJPEG(t, 16, 12)
	good, broken := compressedSample(jpeg), compressedSample(jpeg[:len(jpeg)-2])
	for _, tc := range []struct {
		name         string
		playing      bool
		first, delay time.Duration
	}{
		{"opening", false, 11410 * time.Millisecond, 0},
		{"opening delayed", false, 11410 * time.Millisecond, 700 * time.Millisecond},
		{"playing", true, 7770 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, live, damaged := imagePublisher(1), imagePublisher(3), imagePublisher(4)
				f := newPublisherFixture(t, old)
				f.announce(old, imagePublisher(2), live, damaged)
				view := f.open(t.Context())
				deadline := firstFrameTimeout
				if tc.playing {
					defer f.streamBeforeSilence(t, old, view)()
					deadline = writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				next := tc.first + tc.delay
				for at := tc.first; at < deadline && f.writer.frames == before; at += 100 * time.Millisecond {
					time.Sleep(at - time.Since(start))
					f.checkTrialLimit(t)
					f.publish(damaged, broken)
					if at == next {
						f.publish(live, good)
						next += time.Second
					}
				}
				if !tc.playing {
					defer f.requireView(t, view)()
				}
				if f.writer.frames != before+1 || !bytes.Equal(f.writer.data, jpeg) {
					t.Fatalf("no live JPEG before %s", deadline)
				}
				f.checkSubscriptions(t, live)
			})
		})
	}
}

func TestManagerBrokenCompetitorsBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, a, b := imagePublisher(1), imagePublisher(2), imagePublisher(3)
		f := newPublisherFixture(t, old)
		f.announce(old, a, b, imagePublisher(4))
		view := f.open(t.Context())
		jpeg := testJPEG(t, 16, 12)
		broken := compressedSample(jpeg[:len(jpeg)-2])
		time.Sleep(time.Second)
		admitted := 0
		for range 400 {
			time.Sleep(time.Second / 30)
			f.checkTrialLimit(t)
			for _, ep := range []rtps.Endpoint{a, b} {
				f.lease.mu.Lock()
				if f.lease.subs[ep.GUID] {
					admitted++
				}
				f.lease.mu.Unlock()
				f.publish(ep, broken)
			}
		}
		// Each writer gets at most three early trials plus one normal
		// rotation in this window. Check both work and output.
		const budget = 2 * (3 + 1) * maxProbeFailures
		if admitted == 0 || admitted > budget || f.writer.frames != 0 {
			t.Fatalf("handled %d of 800 damaged packets, wrote %d pictures", admitted, f.writer.frames)
		}
		f.publish(old, f.frame)
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, old)
	})
}

// A lone packet or a batch of announcements can occupy both trial slots.
// The next active publisher still needs a turn before the viewer gives up.
func TestManagerTracksTrafficWithTwoTrials(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		playing, grouped       bool
		writers, live          int
		trigger, first, period time.Duration
	}{
		{"stale packet on open", false, false, 4, 3, 11100 * time.Millisecond, 12600 * time.Millisecond, 100 * time.Millisecond},
		{"stale packet during playback", true, false, 4, 3, 7800 * time.Millisecond, 9 * time.Second, 100 * time.Millisecond},
		{"group on open", false, true, 7, 7, 3500 * time.Millisecond, 12600 * time.Millisecond, 100 * time.Millisecond},
		{"group during playback", true, true, 6, 6, 3500 * time.Millisecond, 7300 * time.Millisecond, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				eps := make([]rtps.Endpoint, tc.writers)
				for i := range eps {
					eps[i] = imagePublisher(byte(i + 1))
				}
				f := newPublisherFixture(t, eps[0])
				if tc.grouped {
					f.announce(eps[:2]...)
				} else {
					f.announce(eps...)
				}
				view := f.open(t.Context())
				deadline := firstFrameTimeout
				if tc.playing {
					defer f.streamBeforeSilence(t, eps[0], view)()
					deadline = writerIdleLimit
				}
				start, before := time.Now(), f.writer.frames
				time.Sleep(tc.trigger)
				if tc.grouped {
					f.announce(eps...)
				} else {
					f.publish(eps[1], f.frame)
				}
				live := eps[tc.live-1]
				for at := tc.first; at < deadline && f.writer.frames == before; at += tc.period {
					time.Sleep(at - time.Since(start))
					f.publish(live, f.frame)
					f.checkTrialLimit(t)
				}
				if f.writer.frames == before {
					t.Fatalf("no frame by %s", deadline)
				}
				if !tc.playing {
					defer f.requireView(t, view)()
				}
				f.checkSubscriptions(t, live)
			})
		})
	}
}
