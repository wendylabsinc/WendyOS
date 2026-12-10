package twincapture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/recording"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

// The base64 JSON and durable protobuf wrapper must also fit a default Linux
// SOCK_SEQPACKET send buffer, which is often smaller than the agent's 1 MiB cap.
const topicChunkBytes = 96 << 10

type topicChunk struct {
	Serial            string `json:"serial"`
	Topic             string `json:"topic"`
	PacketID          string `json:"packet_id"`
	ReceivedUnixNanos int64  `json:"gateway_received_unix_nanos,string"`
	Binary            bool   `json:"binary"`
	Offset            int    `json:"offset"`
	Total             int    `json:"total_bytes"`
	Data              []byte `json:"data"`
}

type topicPacket struct {
	serial string
	msg    *pb.UnitreeTopicMessage
}

func (p topicPacket) size() int { return len(p.serial) + len(p.msg.Topic) + len(p.msg.Data) + 128 }

// The same gateway packet can reach the twin through both an operator session
// and a passive map viewer. Its identity survives both deliveries and retries.
func (p topicPacket) id() (string, error) {
	if p.msg.ReceivedUnixNanos <= 0 {
		// With no gateway timestamp identical readings can be distinct samples.
		// Assign this delivery an ID once for all its chunks and retries.
		id, err := uuid.NewRandom()
		return id.String(), err
	}
	b, err := proto.Marshal(p.msg)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(p.serial))
	h.Write([]byte{0})
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (p topicPacket) write(id string, commit func(*recordingpb.Record) error) error {
	c := topicChunk{Serial: p.serial, Topic: p.msg.Topic, PacketID: id, ReceivedUnixNanos: p.msg.ReceivedUnixNanos, Binary: p.msg.Binary, Total: len(p.msg.Data)}
	for {
		end := min(c.Offset+topicChunkBytes, c.Total)
		c.Data = p.msg.Data[c.Offset:end]
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if err := commit(&recordingpb.Record{Id: id + "-" + strconv.Itoa(c.Offset), Payload: raw}); err != nil {
			return err
		}
		if end == c.Total {
			return nil
		}
		c.Offset = end
	}
}

type streamPacket interface {
	size() int
	id() (string, error)
	write(string, func(*recordingpb.Record) error) error
}

type streamRecorder struct {
	socket  string
	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan streamPacket
	done    chan struct{}
	mu      sync.Mutex
	closed  bool
	bytes   int
	dropped atomic.Uint64
}

func newStreamRecorder(socket string) *streamRecorder {
	ctx, cancel := context.WithCancel(context.Background())
	r := &streamRecorder{socket: socket, ctx: ctx, cancel: cancel, queue: make(chan streamPacket, 512), done: make(chan struct{})}
	go r.run()
	return r
}

// Topic borrows the immutable gRPC message. Marshaling, hashing, storage and
// retries all happen off the robot's observation and control goroutines.
func (r *Recorder) Topic(serial string, msg *pb.UnitreeTopicMessage) {
	if r == nil || r.topics == nil || msg == nil {
		return
	}
	r.topics.enqueue(topicPacket{serial, msg})
}

func (t *streamRecorder) enqueue(p streamPacket) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if t.bytes+p.size() <= queueBytes {
		select {
		case t.queue <- p:
			t.bytes += p.size()
			return
		default:
		}
	}
	t.dropped.Add(1)
}

func (r *streamRecorder) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.queue)
	}
	r.mu.Unlock()
	// Flush in order on a normal shutdown. Unavailable/full recording storage
	// must never prevent the twin from shutting down.
	timer := time.AfterFunc(2*time.Second, r.cancel)
	<-r.done
	timer.Stop()
	r.cancel()
}

func (r *streamRecorder) run() {
	defer close(r.done)
	var conn net.Conn
	var lastWarning time.Time
	report := func(err error) {
		drops := r.dropped.Swap(0)
		if err != nil || drops > 0 {
			log.Printf("Wendy Data stream %s: dropped %d packets; stream error: %v", filepath.Base(r.socket), drops, err)
		}
		lastWarning = time.Now()
	}
	defer func() {
		if conn != nil {
			conn.Close()
		}
		report(nil)
	}()
	commit := func(record *recordingpb.Record) error {
		for r.ctx.Err() == nil {
			var err error
			if conn == nil {
				d := net.Dialer{Timeout: time.Second}
				conn, err = d.DialContext(r.ctx, "unixpacket", r.socket)
			}
			if err == nil {
				err = conn.SetDeadline(time.Now().Add(time.Second))
			}
			if err == nil {
				_, err = recording.Commit(conn, record)
			}
			if err == nil {
				return nil
			}
			if conn != nil {
				conn.Close()
				conn = nil
			}
			if time.Since(lastWarning) >= 5*time.Second {
				report(err)
			}
			select {
			case <-time.After(time.Second):
			case <-r.ctx.Done():
			}
		}
		return r.ctx.Err()
	}
	seen := map[string]bool{}
	var recent [1024]string
	var next int
	for p := range r.queue {
		id, err := p.id()
		if err == nil && !seen[id] {
			err = p.write(id, commit)
			if err == nil {
				delete(seen, recent[next])
				recent[next], seen[id] = id, true
				next = (next + 1) % len(recent)
			}
		}
		r.mu.Lock()
		r.bytes -= p.size()
		r.mu.Unlock()
		if err != nil {
			r.dropped.Add(1)
			if r.ctx.Err() != nil {
				// close() has stopped admission before canceling this context.
				r.dropped.Add(uint64(len(r.queue)))
				report(fmt.Errorf("stopped with uncommitted records: %w", err))
				return
			}
			report(err)
		} else if r.dropped.Load() > 0 && time.Since(lastWarning) >= 5*time.Second {
			report(nil)
		}
	}
}
