package ros2camera

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type formatRejectingWriter struct {
	*fakeWriter
	refused int
}

func (w *formatRejectingWriter) WriteFrame(frame Frame) error {
	if frame.Width != 8 {
		w.refused++
		return errors.New("format change rejected")
	}
	return w.fakeWriter.WriteFrame(frame)
}

func TestManagerTrialWritePreservesSelectedWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		writer := &formatRejectingWriter{fakeWriter: &f.writer}
		f.manager.newWriter = func(string) cameraWriter { return writer }
		core, logs := observer.New(zap.WarnLevel)
		f.manager.logger = zap.New(core)
		view := f.open(t.Context())
		f.publish(old, f.frame)
		defer f.requireView(t, view)()
		f.announce(old, next)
		time.Sleep(6100 * time.Millisecond)
		f.checkSubscriptions(t, old, next)
		bad := compressedSample(testJPEG(t, 16, 12))
		for range maxProbeFailures + 1 {
			f.publish(next, bad)
			time.Sleep(minFrameInterval)
		}
		f.publish(old, []byte("bad CDR"))
		if logs.FilterMessage("decoding ROS 2 camera frame failed").Len() != 1 {
			t.Error("trial suppressed the original publisher's warning")
		}
		if writer.refused != maxProbeFailures {
			t.Errorf("attempted %d rejected writes, want %d", writer.refused, maxProbeFailures)
		}
		f.checkSubscriptions(t, old)
		time.Sleep(minFrameInterval)
		f.publish(old, f.frame)
		if writer.frames != 2 {
			t.Fatal("the selected publisher could not resume")
		}
	})
}

func TestManagerRejectsMissingJPEGTable(t *testing.T) {
	// Some JPEG readers silently substitute zeros. A native viewer can
	// instead reject the same frame and get stuck on the wrong source.
	data := testJPEG(t, 8, 6)
	start := bytes.Index(data, []byte{0xff, 0xdb})
	end := start + 2 + int(binary.BigEndian.Uint16(data[start+2:]))
	withoutTable := append(bytes.Clone(data[:start]), data[end:]...)
	wrongTable := bytes.Clone(data)
	sof := bytes.Index(data, []byte{0xff, 0xc0})
	wrongTable[sof+12] = 3
	for name, damaged := range map[string][]byte{"missing": withoutTable, "undefined": wrongTable} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				old, next := imagePublisher(1), imagePublisher(2)
				f := newPublisherFixture(t, old)
				view := f.open(t.Context())
				f.publish(old, f.frame)
				defer f.requireView(t, view)()
				f.announce(old, next)
				time.Sleep(6100 * time.Millisecond)
				f.checkSubscriptions(t, old, next)
				f.publish(next, compressedSample(damaged))
				f.publish(old, f.frame)
				if f.writer.frames != 2 || !bytes.Equal(f.writer.data, data) {
					t.Fatal("broken picture displaced the original publisher")
				}
				f.checkSubscriptions(t, old)
			})
		})
	}
}

func TestManagerDiscardsJPEGTrialAfterOriginalReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old, next := imagePublisher(1), imagePublisher(2)
		f := newPublisherFixture(t, old)
		f.announce(old, next)
		view := f.open(t.Context())
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, old, next)
		cam := f.manager.cameras[f.camera.ID]
		frame, err := DecodeFrame(next.Type, compressedSample(testJPEG(t, 16, 12)))
		if err != nil {
			t.Fatal(err)
		}
		// Hold the pump until the original has written. The decode may finish
		// but its result must not displace the publisher that just recovered.
		cam.pumpMu.Lock()
		f.manager.checkReplacement(cam, writerKey{f.lease, next.GUID}, cam.recovery.candidate, cam.Path, frame, time.Now(), cap(frame.Data), 0)
		original, err := DecodeFrame(old.Type, f.frame)
		if err != nil {
			cam.pumpMu.Unlock()
			t.Fatal(err)
		}
		f.manager.writeFrame(cam, writerKey{f.lease, old.GUID}, nil, cam.Path, original, time.Now(), false)
		cam.pumpMu.Unlock()
		defer f.requireView(t, view)()
		f.checkSubscriptions(t, old)
		if f.writer.frames != 1 || f.writer.width != 8 {
			t.Fatal("late JPEG replaced the returning publisher")
		}
	})
}

func TestManagerConcurrentJPEGTrials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c, d := imagePublisher(1), imagePublisher(2), imagePublisher(3), imagePublisher(4)
		c.Topic = "rt/other/compressed"
		d.Topic = c.Topic
		f := newPublisherFixture(t, a)
		var other fakeWriter
		f.manager.newWriter = func(path string) cameraWriter {
			if path == f.camera.Path {
				return &f.writer
			}
			return &other
		}
		f.announce(a, b, c, d)
		f.manager.SetContainerConsumers([]string{"camera"})
		defer f.manager.SetContainerConsumers(nil)
		time.Sleep(writerSilence)
		f.checkSubscriptions(t, a, b, c, d)
		frame, err := DecodeFrame(a.Type, f.frame)
		if err != nil {
			t.Fatal(err)
		}
		// Hold result delivery while both cameras get their only picture.
		// Repeated samples on one feed must not take another slot.
		first, second := writerKey{f.lease, b.GUID}, writerKey{f.lease, d.GUID}
		x, y := f.manager.byWriter[first], f.manager.byWriter[second]
		x.pumpMu.Lock()
		y.pumpMu.Lock()
		for range 2 {
			f.manager.checkReplacement(x, first, x.recovery.candidate, f.camera.Path, frame, time.Now(), len(f.frame), 0)
		}
		f.manager.checkReplacement(y, second, y.recovery.candidate, "other", frame, time.Now(), len(f.frame), 0)
		if got := f.manager.probeBytes; got != 2*len(f.frame) {
			t.Errorf("retained %d bytes for two pictures", got)
		}
		y.pumpMu.Unlock()
		x.pumpMu.Unlock()
		f.checkSubscriptions(t, b, d)
		if f.manager.probeBytes != 0 || f.writer.frames != 1 || other.frames != 1 {
			t.Fatal("did not release both pictures after recovery")
		}
	})
}
