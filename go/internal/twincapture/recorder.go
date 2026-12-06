// Package twincapture records the inputs and decisions of live Go2 observers.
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
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"
)

const (
	segmentDuration = 30 * time.Second
	segmentBytes    = 16 << 20
	queueBytes      = 16 << 20
	retainedBytes   = 512 << 20
)

type record struct {
	serial, topic string
	at, published int64
	message       proto.Message // Immutable gRPC receive object, marshaled off the control loop.
	data          []byte
	size          int
}

type Recorder struct {
	dir     string
	queue   chan record
	done    chan struct{}
	mu      sync.Mutex // protects admission and shutdown; never held across file I/O
	closed  bool
	bytes   int
	dropped atomic.Uint64
}

func New(dir string) *Recorder {
	r := &Recorder{dir: dir, queue: make(chan record, 512), done: make(chan struct{})}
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
	<-r.done
}

func (r *Recorder) enqueue(v record) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	// Leave slots for decisions and STOP responses during sensor bursts.
	limit := queueBytes
	if v.message != nil {
		limit -= 64 << 10
		if len(r.queue) >= cap(r.queue)-16 {
			r.dropped.Add(1)
			return
		}
	}
	if r.bytes+v.size <= limit {
		select {
		case r.queue <- v:
			r.bytes += v.size
			return
		default:
		}
	}
	r.dropped.Add(1)
}

func (r *Recorder) Input(serial, topic string, published int64, message proto.Message, payloadBytes int) {
	if r != nil {
		r.enqueue(record{serial: serial, topic: topic, at: time.Now().UnixNano(), published: published, message: message, size: payloadBytes + 256})
	}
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
	r.enqueue(record{serial: serial, topic: topic, at: at, published: at, data: data, size: len(data) + 256})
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
	schemas := []string{"wendy.agent.services.v2.UnitreeTopicMessage", "wendy.agent.services.v2.UnitreeVideoFrame"}
	for index, name := range schemas {
		if err := writer.WriteSchema(&mcap.Schema{ID: uint16(index + 1), Name: name, Encoding: "protobuf", Data: unitreeDescriptor}); err != nil {
			return err
		}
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
		schema, encoding := uint16(3), "json"
		data := v.data
		if v.message != nil {
			schema, encoding = 1, "protobuf"
			if _, video := v.message.(*pb.UnitreeVideoFrame); video {
				schema = 2
			}
			data, err = proto.Marshal(v.message)
			if err != nil {
				return err
			}
		}
		topic := "/go2/" + url.PathEscape(v.serial) + "/" + v.topic
		id := channels[topic]
		if id == 0 {
			id = uint16(len(channels) + 1)
			if id == 0 {
				return fmt.Errorf("too many channels")
			}
			if err := writer.WriteChannel(&mcap.Channel{ID: id, SchemaID: schema, Topic: topic, MessageEncoding: encoding, Metadata: map[string]string{"serial": v.serial}}); err != nil {
				return err
			}
			channels[topic] = id
		}
		published := v.published
		if published <= 0 {
			published = v.at
		}
		if err := writer.WriteMessage(&mcap.Message{ChannelID: id, LogTime: uint64(v.at), PublishTime: uint64(published), Data: data}); err != nil {
			return err
		}
		size += len(data) + 32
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

// The Unitree stream definitions have no imported protobuf dependencies.
var unitreeDescriptor = func() []byte {
	data, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{protodesc.ToFileDescriptorProto(pb.File_wendy_agent_services_v2_unitree_robot_service_proto)}})
	if err != nil {
		panic(err)
	}
	return data
}()
