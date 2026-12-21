//go:build js && wasm

// Graph projection of durable Wendy recordings. WDR archives retain every field.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math"
	"slices"
	"sort"
	"strings"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/recordingpb"
	"google.golang.org/protobuf/proto"
)

const graphLimit = 2048
const maxChannels = 32

type graphPoint struct {
	ID     string    `json:"id"`
	Index  int       `json:"index"`
	Time   float64   `json:"time"`
	Values []float64 `json:"values"`
}
type graphResult struct {
	Channels []string     `json:"channels"`
	Clock    string       `json:"clock"`
	Boot     string       `json:"boot"`
	Points   []graphPoint `json:"points"`
	Records  int          `json:"records"`
	Skipped  int          `json:"skipped"`
	File     string       `json:"file,omitempty"`
	next     int
}

func (g *graphResult) add(names []string, clock, boot string, p graphPoint) {
	if !slices.Equal(names, g.Channels) || clock != g.Clock || boot != g.Boot {
		g.Channels, g.Clock, g.Boot = names, clock, boot
		g.Points, g.next = nil, 0
	}
	if len(g.Points) < graphLimit {
		g.Points = append(g.Points, p)
		return
	}
	g.Points[g.next] = p
	g.next = (g.next + 1) % graphLimit
}
func (g *graphResult) finish() {
	if g.next > 0 {
		g.Points = append(slices.Clone(g.Points[g.next:]), g.Points[:g.next]...)
	}
}
func columnValue(c *pb.SampleColumn, i int) (float64, bool) {
	if v := c.GetFloat64Values().GetValues(); i < len(v) {
		return v[i], true
	}
	if v := c.GetFloat32Values().GetValues(); i < len(v) {
		return float64(v[i]), true
	}
	if v := c.GetIntValues().GetValues(); i < len(v) {
		return float64(v[i]), true
	}
	if v := c.GetUintValues().GetValues(); i < len(v) {
		return float64(v[i]), true
	}
	if v := c.GetBoolValues().GetValues(); i < len(v) {
		if v[i] {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func (g *graphResult) project(r *pb.StoredRecord) bool {
	record, desc := r.GetRecord(), r.GetStreamDescriptor()
	if record == nil || desc == nil || record.GetId() == "" {
		return false
	}
	names := make([]string, 0, len(desc.Channels))
	for _, c := range desc.Channels {
		name := c.Name
		if c.Unit != "" {
			name += " (" + c.Unit + ")"
		}
		names = append(names, name)
	}
	if len(names) > maxChannels {
		return false
	}
	timing := record.Timing
	var value func(int, int) (float64, bool)
	count := 0
	switch {
	case desc.Schema == "wendy.agent.apps.v1.TimeSeriesBatch":
		batch := new(pb.TimeSeriesBatch)
		if proto.Unmarshal(record.Payload, batch) != nil || len(batch.Columns) != len(names) {
			return false
		}
		timing = batch.Timing
		count = int(timing.GetCount())
		value = func(row, col int) (float64, bool) { return columnValue(batch.Columns[col], row) }
	case desc.Schema == "example.vibration.xyz-float32-le-interleaved.v1" && len(names) == 3:
		count = int(timing.GetCount())
		if len(record.Payload)/12 != count || len(record.Payload)%12 != 0 {
			return false
		}
		value = func(row, col int) (float64, bool) {
			return float64(math.Float32frombits(binary.LittleEndian.Uint32(record.Payload[(row*3+col)*4:]))), true
		}
	case strings.Split(desc.MediaType, ";")[0] == "application/json":
		var fields map[string]json.RawMessage
		if json.Unmarshal(record.Payload, &fields) != nil {
			return false
		}
		keys := make([]string, 0)
		if len(names) == 0 {
			for key, raw := range fields {
				if key == desc.TimestampField {
					continue
				}
				var n *float64
				if json.Unmarshal(raw, &n) == nil && n != nil {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			names = keys
		} else {
			for _, c := range desc.Channels {
				keys = append(keys, c.Name)
			}
		}
		if len(keys) == 0 || len(keys) > maxChannels || timing.GetCount() > 1 {
			return false
		}
		values := make([]float64, len(keys))
		for i, key := range keys {
			var n *float64
			if json.Unmarshal(fields[key], &n) != nil || n == nil {
				return false
			}
			values[i] = *n
		}
		if timing == nil && desc.TimestampField != "" {
			var ns int64
			if raw := fields[desc.TimestampField]; len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &ns) != nil {
				return false
			}
			timing = &pb.SampleTiming{Clock: desc.Clock, BootId: record.BootId, Count: 1, TimestampsNanos: []int64{ns}}
		}
		count = 1
		value = func(_, col int) (float64, bool) { return values[col], true }
	default:
		return false
	}
	if count <= 0 || len(names) == 0 {
		return false
	}
	clock, boot := timing.GetClock(), timing.GetBootId()
	if timing == nil {
		clock, boot = "Agent receipt (CLOCK_BOOTTIME)", r.ReceiptBootId
	}
	if timing != nil && len(timing.TimestampsNanos) != count && (len(timing.TimestampsNanos) != 0 || timing.StartNanos == nil || (count > 1 && timing.GetPeriodNanos() <= 0)) {
		return false
	}
	for i := max(0, count-graphLimit); i < count; i++ {
		ns := r.ReceiptBoottimeNanos
		if timing != nil {
			if len(timing.TimestampsNanos) > 0 {
				ns = timing.TimestampsNanos[i]
			} else {
				ns = timing.GetStartNanos() + int64(i)*timing.GetPeriodNanos()
			}
		}
		vals := make([]float64, len(names))
		for j := range vals {
			v, ok := value(i, j)
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
				return false
			}
			vals[j] = v
		}
		g.add(names, clock, boot, graphPoint{record.Id, i, float64(ns) / 1e9, vals})
	}
	return true
}

// The framing used by WendyOS data.WriteRecording, whose agent package includes native disk syscalls.
func appendWDR(out *bytes.Buffer, r *pb.StoredRecord) error {
	body, err := proto.Marshal(r)
	if err != nil {
		return err
	}
	if len(body) > (1<<20)+(64<<10) || out.Len()+8+len(body) > 32<<20 {
		return fmt.Errorf("export exceeds the browser chunk limit")
	}
	var header [8]byte
	binary.BigEndian.PutUint32(header[:4], uint32(len(body)))
	binary.BigEndian.PutUint32(header[4:], crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli)))
	out.Write(header[:])
	out.Write(body)
	return nil
}
