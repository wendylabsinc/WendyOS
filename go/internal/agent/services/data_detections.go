package services

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An exact subscription to this aggregate selects live camera detections on
// DataService.Events. '*' cannot be the name of a campaign. Ordinary event
// and notification readers neither see the feed nor share its retention.
const (
	detectionApp       = data.CampaignAppPrefix + "*"
	detectionEvent     = "detections"
	detectionCursor    = "detections-v1-"
	detectionRetention = 10 * time.Second
	detectionCapacity  = 512
	// Keep a response below the default gRPC receive limit even at 100
	// detections per picture and 128-byte labels requiring JSON escapes.
	detectionPage = 24
)

// The picture coordinates are exactly those in events.jsonl. Age is measured
// on the agent at read time so consumers need no shared wall clock. ObservedAt
// is prediction receipt, or the matching Go2 video frame's gateway receipt
// when time_basis says so. Neither is an asserted exposure timestamp.
type detectionFrame struct {
	go2        *go2Frame
	Sequence   uint64              `json:"sequence"`
	AppID      string              `json:"app_id"`
	Name       string              `json:"name"`
	ObservedAt time.Time           `json:"observed_at"`
	AgeMS      int64               `json:"age_ms"`
	Attributes detectionAttributes `json:"attributes"`
}

type detectionAttributes struct {
	*go2FramePosture
	TimeBasis  string                  `json:"time_basis,omitempty"`
	Revision   string                  `json:"campaign_revision"`
	SourceID   string                  `json:"source_id"`
	Labels     []string                `json:"labels"`
	Width      int                     `json:"width"`
	Height     int                     `json:"height"`
	Detections []data.PictureDetection `json:"detections"`
	Engine     string                  `json:"engine,omitempty"`
	Dropped    uint64                  `json:"runtime_results_dropped,omitempty"`
}

// The bounded live tail never fsyncs a camera's frame rate to the durable
// event journal. Readers have independent cursors and never hold the lock
// during encoding or I/O. Only episode recording persists predictions.
type detectionFeed struct {
	mu       sync.Mutex
	epoch    string
	sequence uint64
	frames   []detectionFrame
}

func (f *detectionFeed) expire(now time.Time) {
	// Workers can deliver results out of timestamp order across campaigns.
	f.frames = slices.DeleteFunc(f.frames, func(frame detectionFrame) bool {
		return now.Sub(frame.ObservedAt) >= detectionRetention
	})
}

func (f *detectionFeed) publish(c data.Campaign, result inference.Result, boxes []data.PictureDetection, now time.Time) {
	f.publishFrame(c, result, boxes, now, nil)
}

func (f *detectionFeed) publishFrame(c data.Campaign, result inference.Result, boxes []data.PictureDetection, now time.Time, go2 *go2Frame) {
	if c.Go2LiveOnly != (go2 != nil) {
		return
	}
	// Keep masks in the episode and in the latest labels. The bounded live
	// feed publishes boxes only and must not mutate either caller's slice.
	if slices.ContainsFunc(boxes, func(box data.PictureDetection) bool { return len(box.Mask64) != 0 }) {
		boxes = slices.Clone(boxes)
		for i := range boxes {
			boxes[i].Mask64 = nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	observed := result.ReceivedAt
	if observed.IsZero() {
		observed = now
	}
	if now.Sub(observed) >= detectionRetention {
		return
	}
	f.expire(now)
	if len(f.frames) >= detectionCapacity {
		f.frames[0] = detectionFrame{}
		f.frames = f.frames[1:]
	}
	f.sequence++
	// The configuration and the prediction slice are immutable after scoring.
	frame := detectionFrame{
		go2:      go2,
		Sequence: f.sequence, AppID: data.CampaignAppID(c.Name), Name: detectionEvent, ObservedAt: observed,
		Attributes: detectionAttributes{
			Revision: c.Revision, SourceID: result.SourceID, Labels: c.Inference.Labels,
			Width: result.Width, Height: result.Height, Detections: boxes,
			Engine: result.Engine, Dropped: result.DroppedResults,
		},
	}
	if go2 != nil {
		frame.Attributes.TimeBasis = "gateway_frame_receipt"
		frame.Attributes.go2FramePosture = &go2.posture
	}
	f.frames = append(f.frames, frame)
}

// A disarmed, restarted or replaced job must not seed a new viewer with
// positions from its old camera subscriptions. Invalidate outstanding
// cursors so existing readers drop those positions as well.
// An empty source retires all cameras in the campaign.
func (f *detectionFeed) retire(campaign, source string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	app := data.CampaignAppID(campaign)
	previous := len(f.frames)
	f.frames = slices.DeleteFunc(f.frames, func(frame detectionFrame) bool {
		return frame.AppID == app && (source == "" || frame.Attributes.SourceID == source)
	})
	if len(f.frames) != previous {
		f.epoch = ""
	}
}

func (f *detectionFeed) page(cursor string, replay bool, now time.Time) ([]detectionFrame, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expire(now)
	if f.epoch == "" {
		f.epoch = detectionCursor + uuid.NewString()
	}
	var after uint64
	gap := false
	if cursor == "" {
		if !replay {
			after = f.sequence
		}
	} else {
		epoch, suffix, ok := strings.Cut(cursor, ":")
		n, err := strconv.ParseUint(suffix, 10, 64)
		if !ok || err != nil || !strings.HasPrefix(epoch, detectionCursor) {
			return nil, "", false, status.Error(codes.InvalidArgument, "invalid detections cursor")
		}
		if epoch != f.epoch {
			gap = true
		} else if n > f.sequence {
			return nil, "", false, status.Error(codes.FailedPrecondition, "detections cursor is ahead of this agent")
		} else {
			after = n
			gap = after < f.sequence && (len(f.frames) == 0 || after+1 < f.frames[0].Sequence)
		}
	}
	out := make([]detectionFrame, 0, min(len(f.frames), detectionPage))
	tail := f.sequence
	for _, frame := range f.frames {
		if frame.Sequence <= after {
			continue
		}
		frame.AgeMS = max(0, now.Sub(frame.ObservedAt).Milliseconds())
		out = append(out, frame)
		if len(out) == detectionPage {
			tail = frame.Sequence
			break
		}
	}
	return out, fmt.Sprintf("%s:%d", f.epoch, tail), gap, nil
}

func (f *detectionFeed) events(cursor string, replay bool, now time.Time, canRead func(*go2Frame) bool) (*agentpbv2.DataEventsResponse, error) {
	page, next, gap, err := f.page(cursor, replay, now)
	if err != nil {
		return nil, err
	}
	page = slices.DeleteFunc(page, func(row detectionFrame) bool {
		return row.go2 != nil && (canRead == nil || !canRead(row.go2))
	})
	raw, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	return &agentpbv2.DataEventsResponse{EventsJson: raw, Cursor: next, Gap: gap}, nil
}
