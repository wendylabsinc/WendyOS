package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
)

// A sensor source that asks for a picture (capture.store: picture or both)
// gets one through the camera path: its readings are drawn (sensor_picture.go)
// and published as a produced source (video_produced_source.go), and the
// camera recorder records that source as it records any camera, into
// cameras/<source>/ with the same per-frame index. The produced source lives
// only while a recording holds it.

// sensorPictureQueue is how many readings may wait to be drawn before one is
// passed over. Drawing is kept off the path that publishes a reading; a
// reading passed over leaves a gap in the frame numbers.
const sensorPictureQueue = 4

// sensorPictures makes the pictures recordings ask for, one produced source
// per topic however many recordings hold it.
type sensorPictures struct {
	bridge sensorTopicBridge
	// video is the camera path, nil or returning nil on an agent without one.
	video func() *VideoService
	// monotonicMapping is the camera recorder's test seam over
	// data.SampleMonotonicMapping, which only Linux implements.
	monotonicMapping func() (data.MonotonicMappingSample, error)

	mu   sync.Mutex
	live map[string]*livePicture
}

// livePicture is one topic's readings being drawn and published.
type livePicture struct {
	topic, key string
	holders    int
	stop       func()
}

// whyNotRendered says why a topic's readings cannot be recorded as a picture
// now, or nothing when they can.
func (p *sensorPictures) whyNotRendered(topic string) string {
	if p.video == nil || p.video() == nil {
		return "this agent has no camera path to record a picture through"
	}
	for _, open := range p.bridge.Topics() {
		if open.Name != topic {
			continue
		}
		if open.Grid == nil {
			return fmt.Sprintf("its readings (%s) are not a grid of values, which is what can be rendered", open.Type)
		}
		return ""
	}
	return "its topic is not open"
}

// hold starts drawing topic's readings, or joins the drawing already under
// way, until release.
func (p *sensorPictures) hold(topic string) (*livePicture, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if live := p.live[topic]; live != nil {
		live.holders++
		return live, nil
	}
	key, source, remove, err := p.video().addProducedSource(topic)
	if err != nil {
		return nil, err
	}
	type reading struct {
		message ros2sensor.Message
		number  uint32
	}
	readings := make(chan reading, sensorPictureQueue)
	stopped, done := make(chan struct{}), make(chan struct{})
	var samples atomic.Uint32
	removeTap := p.bridge.Tap(func(m ros2sensor.Message) {
		if m.Topic != topic || m.Grid == nil {
			return
		}
		// Every reading is counted, drawn or not, so the numbers say which
		// readings the pictures are of.
		number := samples.Add(1)
		if !source.wanted() {
			return
		}
		// The values are the transport's until this returns.
		drawn := ros2sensor.Message{Grid: m.Grid, Values: bytes.Clone(m.Values), Taken: m.Taken}
		select {
		case readings <- reading{drawn, number}:
		default:
		}
	})
	go func() {
		defer close(done)
		for {
			select {
			case <-stopped:
				return
			case r := <-readings:
				if frame, err := sensorPictureFrame(r.message, r.number); err == nil {
					source.publish(frame)
				}
			}
		}
	}()
	live := &livePicture{topic: topic, key: key, holders: 1, stop: func() {
		removeTap()
		close(stopped)
		<-done
		remove()
	}}
	if p.live == nil {
		p.live = make(map[string]*livePicture)
	}
	p.live[topic] = live
	return live, nil
}

func (p *sensorPictures) release(live *livePicture) {
	p.mu.Lock()
	live.holders--
	last := live.holders == 0
	if last {
		delete(p.live, live.topic)
	}
	p.mu.Unlock()
	if last {
		live.stop()
	}
}

// sensorPictureCapture is one source's picture in one episode.
type sensorPictureCapture struct {
	source   data.Source
	pictures *sensorPictures
	live     *livePicture
	cancel   context.CancelFunc
	started  chan sensorPictureStart
	whyNot   string
}

type sensorPictureStart struct {
	capture *cameraCapture
	err     error
}

// record starts recording a picture of source's topic into the episode. It
// does not wait for the first picture: a sensor that is silent when the
// episode starts must not hold the episode up, so the camera recorder joins
// in the background and what it achieved is known at stop.
func (p *sensorPictures) record(session data.CaptureSession, source data.Source, topic string) *sensorPictureCapture {
	c := &sensorPictureCapture{source: source, pictures: p}
	if c.whyNot = p.whyNotRendered(topic); c.whyNot != "" {
		return c
	}
	live, err := p.hold(topic)
	if err != nil {
		c.whyNot = err.Error()
		return c
	}
	c.live = live
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.started = make(chan sensorPictureStart, 1)
	recorder := &cameraDataAdapter{video: p.video(), monotonicMapping: p.monotonicMapping}
	// The capture block is the camera recorder's own default: video.
	pictured := data.Source{ID: source.ID, Kind: source.Kind, ClockDomain: producedFrameClock, Healthy: true, Detail: source.Detail}
	go func() {
		capture, err := recorder.startSource(ctx, session, pictured, videoSource{kind: sourceProduced, key: live.key}, 0)
		c.started <- sensorPictureStart{capture, err}
	}()
	return c
}

// stop ends the recording and reports it, or why there is none.
func (c *sensorPictureCapture) stop(ctx context.Context) (result *data.CaptureResult, whyNot string, err error) {
	if c.started == nil {
		return nil, c.whyNot, nil
	}
	c.cancel()
	start := <-c.started
	defer c.pictures.release(c.live)
	if errors.Is(start.err, context.Canceled) {
		return nil, "the episode ended before the first picture was recorded", nil
	}
	if start.err != nil {
		return nil, start.err.Error(), nil
	}
	results, err := start.capture.Stop(ctx)
	if len(results) == 0 {
		return nil, "the camera recorder reported nothing", err
	}
	return &results[0], "", err
}

// sensorPicturedCapture is an episode's sensor recording when a source asked
// for a picture: the bag, when any source keeps its data, and the pictures.
type sensorPicturedCapture struct {
	bag      *sensorROS2Capture
	pictures []*sensorPictureCapture
	// notes are said of a source whatever its recordings report.
	notes map[string]string

	stopOnce   sync.Once
	stopResult []data.CaptureResult
	stopErr    error
}

func joinDetail(parts ...string) string {
	var said []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			said = append(said, part)
		}
	}
	return strings.Join(said, "; ")
}

// Stop reports one result per source: the bag's, with what became of the
// picture said beside it, or the picture's own for a source that keeps only
// that.
func (c *sensorPicturedCapture) Stop(ctx context.Context) ([]data.CaptureResult, error) {
	c.stopOnce.Do(func() {
		if c.bag != nil {
			c.stopResult, c.stopErr = c.bag.Stop(ctx)
		}
		of := func(id string) *data.CaptureResult {
			for i := range c.stopResult {
				if c.stopResult[i].SourceID == id {
					return &c.stopResult[i]
				}
			}
			return nil
		}
		for _, picture := range c.pictures {
			recorded, whyNot, err := picture.stop(ctx)
			c.stopErr = errors.Join(c.stopErr, err)
			result := of(picture.source.ID)
			switch {
			case recorded != nil && result != nil:
				result.SourceDetail = joinDetail(result.SourceDetail, fmt.Sprintf("picture: %d frames recorded as video", recorded.Count), recorded.SourceDetail)
				result.Mappings = append(result.Mappings, recorded.Mappings...)
			case recorded != nil:
				c.stopResult = append(c.stopResult, *recorded)
			case result != nil:
				result.SourceDetail = joinDetail(result.SourceDetail, "picture not recorded: "+whyNot)
			default:
				c.stopResult = append(c.stopResult, data.CaptureResult{SourceID: picture.source.ID, SourceDetail: "picture not recorded: " + whyNot})
			}
		}
		for id, note := range c.notes {
			if result := of(id); result != nil {
				result.SourceDetail = joinDetail(note, result.SourceDetail)
			}
		}
	})
	return c.stopResult, c.stopErr
}

// DeployWarnings says, when a campaign is deployed, which of its sensor
// sources ask for a picture that cannot be made here.
func (a *sensorROS2DataAdapter) DeployWarnings(_ context.Context, campaign data.Campaign) []string {
	var warnings []string
	for _, source := range campaign.Sources {
		if source.ROS2 == "" || !source.Capture.StoresPicture() {
			continue
		}
		// A selector names its topic from the first slash on: a ROS 2 topic
		// name is absolute.
		slash := strings.Index(source.ROS2, "/")
		if slash < 0 || !ros2sensor.IsBridgeTopic(source.ROS2[slash:]) {
			warnings = append(warnings, fmt.Sprintf("ros2: %s asks for store: %s, but a picture is made only of a sensor topic this agent publishes itself (%s... or %s...); its readings are recorded as data and no picture is made", source.ROS2, source.Capture.Store, ros2sensor.TopicPrefix, ros2sensor.DeviceTopicPrefix))
			continue
		}
		topic := source.ROS2[slash:]
		if why := a.pictures.whyNotRendered(topic); why != "" && why != "its topic is not open" {
			warnings = append(warnings, fmt.Sprintf("ros2: %s asks for store: %s, but no picture can be made of it: %s; its readings are recorded as data", source.ROS2, source.Capture.Store, why))
		}
	}
	return warnings
}
