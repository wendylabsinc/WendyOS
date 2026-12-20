package twin

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
)

const go2NavigationTimingBlocked = "Walking unavailable. The Go2 LiDAR does not report a precise capture time."

// All viewers of this robot and scan share one physical sensor sampler. The
// odometry subscription owns its lifetime and closes it after viewers leave.
type roomGo2Feed struct {
	track         *go2DisplayTrack
	ctx           context.Context
	lastRead      time.Time
	frame, digest string
	cancel        context.CancelFunc
	ready         chan struct{}
	mu            sync.Mutex
	latest        roomGo2Reading
}

func (s *Server) roomGo2Feed(track *go2DisplayTrack, frame, digest string) *roomGo2Feed {
	s.roomFeedMu.Lock()
	defer s.roomFeedMu.Unlock()
	siteID, _, _ := strings.Cut(strings.ToLower(frame), "/")
	if s.roomFeeds == nil {
		s.roomFeeds = make(map[string]*roomGo2Feed)
	}
	f := s.roomFeeds[siteID]
	if f != nil && f.ctx.Err() == nil && f.track == track && f.frame == frame && f.digest == digest {
		f.lastRead = time.Now()
		return f
	}
	if f != nil {
		f.cancel()
	}
	ctx, cancel := context.WithCancel(track.ctx)
	f = &roomGo2Feed{ctx: ctx, lastRead: time.Now(), track: track, frame: frame, digest: digest, cancel: cancel, ready: make(chan struct{})}
	f.latest = f.empty("Waiting for live Go2 sensor readings.")
	s.roomFeeds[siteID] = f
	go s.sampleRoomGo2(ctx, siteID, f)
	return f
}

func (f *roomGo2Feed) empty(reason string) roomGo2Reading {
	return roomGo2Reading{Status: "unavailable", Source: "physical", Serial: f.track.serial, Frame: f.frame, Digest: f.digest, Reason: reason}
}

func (f *roomGo2Feed) read(ctx context.Context) roomGo2Reading {
	select {
	case <-f.ready:
	case <-ctx.Done():
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.latest
	if ctx.Err() != nil || f.ctx.Err() != nil || (out.Expires != 0 && out.Expires <= float64(time.Now().UnixMilli())/1000) {
		return f.empty("Waiting for fresh Go2 sensor readings.")
	}
	return out
}

func (s *Server) sampleRoomGo2(ctx context.Context, siteID string, f *roomGo2Feed) {
	defer func() {
		s.roomFeedMu.Lock()
		defer s.roomFeedMu.Unlock()
		f.cancel()
		if s.roomFeeds[siteID] == f {
			delete(s.roomFeeds, siteID)
		}
	}()
	var ready sync.Once
	notify := func() { ready.Do(func() { close(f.ready) }) }
	defer notify()
	for ctx.Err() == nil {
		s.roomFeedMu.Lock()
		if time.Since(f.lastRead) > time.Minute {
			f.cancel()
			s.roomFeedMu.Unlock()
			return
		}
		s.roomFeedMu.Unlock()
		// Once the robot is stationary in a measured spot the odometry
		// subscription monitors it. Full geometry matching resumes on motion.
		var geometry *twinrobot.SiteFusionRequest
		if !f.track.stationaryRoomLocked(f.frame, f.digest, time.Now()) {
			if room, err := s.Store.Frame(f.frame); err == nil && room.LocalizationGeometry != nil && strings.EqualFold(room.LocalizationGeometry.Frame, f.frame) {
				input := room.localizationMap(f.frame, f.track.serial)
				geometry = &input
			}
		}
		reading, err := twinrobot.ReadGo2Sensors(ctx, s.Conn, f.track.serial, geometry, s.capture)
		if ctx.Err() != nil {
			return
		}
		out := f.empty("Waiting for live Go2 sensor readings.")
		if err != nil {
			out.Reason = "Go2 sensor stream unavailable."
		} else if !reading.Received.IsZero() {
			out.Status, out.Reason = "observing", reading.Reason
			out.Camera, out.Lidar, out.Odometry = reading.Camera, reading.Lidar, reading.Odometry
			if reading.Snapshot.TimingUnavailable || reading.Snapshot.UsingArrivalTiming {
				out.NavigationBlockedReason = go2NavigationTimingBlocked
			}
			out.Observed = float64(reading.Received.UnixMilli()) / 1000
			out.Expires = out.Observed + 4
			out.mapPose(reading.Snapshot, f.frame, f.digest, time.Now())
			f.track.refreshDisplayAisle(f.frame, f.digest, reading)
			s.reacquireDisplayGo2(ctx, f.track, f.frame, f.digest, reading)
		}
		f.mu.Lock()
		if out.Observed > 0 || f.latest.Expires <= float64(time.Now().UnixMilli())/1000 {
			f.latest = out
		}
		f.mu.Unlock()
		notify()
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}
