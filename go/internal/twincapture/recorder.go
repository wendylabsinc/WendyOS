// Package twincapture records Go2 telemetry in Wendy Data and controller decisions in MCAP.
package twincapture

import (
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/foxglove/mcap/go/mcap"
)

const (
	segmentDuration = 30 * time.Second
	segmentBytes    = 16 << 20
	queueBytes      = 16 << 20
	retainedBytes   = 512 << 20
)

type record struct {
	serial, topic string
	at            int64
	data          []byte
	size          int
}

type Recorder struct {
	topics    *streamRecorder
	positions *streamRecorder
	dir       string
	queue     chan record
	done      chan struct{}
	mu        sync.Mutex // protects admission and shutdown; never held across file I/O
	closed    bool
	bytes     int
	dropped   atomic.Uint64
}

func New(dir, streamDir string) *Recorder {
	r := &Recorder{dir: dir, queue: make(chan record, 512), done: make(chan struct{})}
	if streamDir != "" {
		r.positions = newStreamRecorder(filepath.Join(streamDir, "camera-frame-positions.sock"))
		r.topics = newStreamRecorder(filepath.Join(streamDir, "go2-telemetry.sock"))
	} else {
		log.Print("Wendy Data twin recording is unavailable: WENDY_DATA_STREAM_DIR is missing")
	}
	go r.run()
	return r
}

func (r *Recorder) Close() {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	r.mu.Unlock()
	r.topics.close()
	r.positions.close()
	<-r.done
}

func (r *Recorder) enqueue(v record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if r.bytes+v.size <= queueBytes {
		select {
		case r.queue <- v:
			r.bytes += v.size
			return
		default:
		}
	}
	r.dropped.Add(1)
}

// Event snapshots small controller values before the caller releases its lock.
func (r *Recorder) Event(serial, topic string, value any) {
	if r == nil {
		return
	}
	at := time.Now().UnixNano()
	data, err := json.Marshal(value)
	if err != nil {
		r.dropped.Add(1)
		return
	}
	r.enqueue(record{serial: serial, topic: topic, at: at, data: data, size: len(data) + 256})
}

func (r *Recorder) release(v record) {
	r.mu.Lock()
	r.bytes -= v.size
	r.mu.Unlock()
}

func (r *Recorder) run() {
	defer close(r.done)
	// Only completed segments are downloadable. Discard an unfinished segment
	// left behind if the service lost power before the MCAP footer was written.
	partials, _ := filepath.Glob(filepath.Join(r.dir, "go2-*.mcap.partial"))
	for _, path := range partials {
		if segmentName.MatchString(strings.TrimSuffix(filepath.Base(path), ".partial")) {
			_ = os.Remove(path)
		}
	}
	var retryAfter time.Time
	for first := range r.queue {
		r.release(first)
		if time.Now().Before(retryAfter) {
			r.dropped.Add(1)
			continue
		}
		if err := r.writeSegment(first); err != nil {
			log.Printf("Go2 MCAP recording: %v", err)
			retryAfter = time.Now().Add(5 * time.Second)
		}
	}
}

func (r *Recorder) writeSegment(first record) (err error) {
	count := uint64(1)
	var previousDrops uint64
	defer func() {
		if err != nil {
			r.dropped.Add(count + previousDrops)
		}
	}()
	if err := os.MkdirAll(r.dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(r.dir, "go2-"+time.Now().UTC().Format("20060102T150405.000000000Z")+"-*.mcap.partial")
	if err != nil {
		return err
	}
	defer func() { file.Close(); os.Remove(file.Name()) }()
	writer, err := mcap.NewWriter(file, &mcap.WriterOptions{Chunked: true, Compression: mcap.CompressionLZ4, CompressionLevel: mcap.CompressionLevelFastest, IncludeCRC: true})
	if err != nil {
		return err
	}
	if err := writer.WriteHeader(&mcap.Header{}); err != nil {
		return err
	}
	if err := writer.WriteSchema(&mcap.Schema{ID: 3, Name: "wendy.Go2Behavior", Encoding: "jsonschema", Data: []byte(`{"type":"object","additionalProperties":true}`)}); err != nil {
		return err
	}

	channels := map[string]uint16{}
	timer := time.NewTimer(segmentDuration)
	defer timer.Stop()
	size := 0
	v := first
	for {
		topic := "/go2/" + url.PathEscape(v.serial) + "/" + v.topic
		id := channels[topic]
		if id == 0 {
			id = uint16(len(channels) + 1)
			if id == 0 {
				return fmt.Errorf("too many channels")
			}
			if err := writer.WriteChannel(&mcap.Channel{ID: id, SchemaID: 3, Topic: topic, MessageEncoding: "json", Metadata: map[string]string{"serial": v.serial}}); err != nil {
				return err
			}
			channels[topic] = id
		}
		if err := writer.WriteMessage(&mcap.Message{ChannelID: id, LogTime: uint64(v.at), PublishTime: uint64(v.at), Data: v.data}); err != nil {
			return err
		}
		size += len(v.data) + 32
		if size >= segmentBytes {
			break
		}
		select {
		case next, ok := <-r.queue:
			if ok {
				r.release(next)
				v = next
				count++
				continue
			}
		case <-timer.C:
		}
		break
	}
	previousDrops = r.dropped.Swap(0)
	if err := writer.WriteMetadata(&mcap.Metadata{Name: "wendy.capture", Metadata: map[string]string{"dropped_records": strconv.FormatUint(previousDrops, 10)}}); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), strings.TrimSuffix(file.Name(), ".partial")); err != nil {
		return err
	}
	count, previousDrops = 0, 0
	return r.prune(retainedBytes)
}
