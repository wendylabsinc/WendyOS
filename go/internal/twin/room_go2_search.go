package twin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/displayregistration"
	"github.com/wendylabsinc/wendy/go/internal/twinrobot/sitenav"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
)

// An operator-confirmed search area and a reference camera view. Neither is
// odometry or a current location. These values never feed robot control.
type aisleSearch struct {
	Serial     string                    `json:"serial"`
	Frame      string                    `json:"frame"`
	Digest     string                    `json:"room_sha256"`
	Profile    displayregistration.Aisle `json:"aisle"`
	Reference  roomGo2Pose               `json:"approximate_visual_room_pose"`
	Appearance []byte                    `json:"appearance_32x18"`
}

type aisleSearchCandidate struct {
	epoch         uuid.UUID
	frame, digest string
	scan          [32]byte
	at, camera    time.Time
	fit, odom     roomGo2Pose
}

func (s *Store) aisleSearchPath(frame, serial string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(frame) + "\x00" + serial))
	return filepath.Join(s.directory, hex.EncodeToString(sum[:])+".aisle-search")
}

func (s *Store) saveAisleSearch(frame, serial string, search *aisleSearch) error {
	path := s.aisleSearchPath(frame, serial)
	if search == nil {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		return atomicfile.SyncDirectory(s.directory)
	}
	data, err := json.Marshal(search)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0600)
}

func (s *Store) loadAisleSearch(frame, digest, serial string) *aisleSearch {
	file, err := os.Open(s.aisleSearchPath(frame, serial))
	if err != nil {
		return nil
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(data) > 4096 {
		return nil
	}
	var saved aisleSearch
	if json.Unmarshal(data, &saved) != nil || !strings.EqualFold(saved.Frame, frame) || saved.Digest != digest || saved.Serial != serial || !saved.Profile.Valid() || len(saved.Appearance) != 32*18 {
		return nil
	}
	return &saved
}

// Only spatial luma means are retained. The complete onboard frame is discarded
// after this observation. Reject a flat or covered lens in both the template
// and the query, even if it happens to produce similar coarse colours.
func sceneDescriptor(gray []byte) []byte {
	const w, h = 1280, 720
	if len(gray) != w*h {
		return nil
	}
	descriptor := make([]byte, 32*18)
	for y := 0; y < h; y += 40 {
		for x := 0; x < w; x += 40 {
			sum := 0
			for i := y; i < y+40; i += 2 {
				for j := x; j < x+40; j += 2 {
					sum += int(gray[i*w+j])
				}
			}
			descriptor[(y/40)*32+x/40] = byte(sum / 400)
		}
	}
	return descriptor
}

func matchScene(a, b []byte) bool {
	if len(a) != 32*18 || len(b) != len(a) {
		return false
	}
	agreements := 0
	for region := 0; region < 4; region++ {
		startX, startY := (region%2)*16, (region/2)*9
		var sa, sb, aa, bb, ab float64
		const cells = 16 * 9
		for y := startY; y < startY+9; y++ {
			for x := startX; x < startX+16; x++ {
				i := y*32 + x
				u, v := float64(a[i]), float64(b[i])
				sa += u
				sb += v
				aa += u * u
				bb += v * v
				ab += u * v
			}
		}
		va, vb := aa-sa*sa/cells, bb-sb*sb/cells
		if va < 100*cells || vb < 100*cells {
			continue
		}
		if (ab-sa*sb/cells)/math.Sqrt(va*vb) >= .93 {
			agreements++
		}
	}
	return agreements >= 3
}

func observedScene(ctx context.Context, r twinrobot.SensorReading) []byte {
	if !r.Camera || !sitenav.Fresh(r.DisplayObserved, time.Now()) || !sitenav.Fresh(r.DisplayCameraReceived, time.Now()) || r.DisplayCameraReceived.Sub(r.DisplayObserved).Abs() > 500*time.Millisecond {
		return nil
	}
	return observedCameraScene(ctx, r)
}

func observedCameraScene(ctx context.Context, r twinrobot.SensorReading) []byte {
	if !r.Camera || !sitenav.Fresh(r.DisplayCameraReceived, time.Now()) {
		return nil
	}
	gray, err := twinvision.DecodeGo2Keyframe(ctx, r.DisplayKeyframe)
	if err != nil || !sitenav.Fresh(r.DisplayCameraReceived, time.Now()) {
		return nil
	}
	return sceneDescriptor(gray)
}

func (s *Server) reacquireDisplayGo2(ctx context.Context, t *go2DisplayTrack, frame, digest string, r twinrobot.SensorReading) {
	t.mu.Lock()
	searching := t.anchor == nil && t.ctx.Err() == nil && (t.motion.at.IsZero() || t.motion.quiet)
	t.mu.Unlock()
	if !searching || !r.Camera || !r.Lidar || !r.Odometry || r.DisplayObserved.IsZero() {
		return
	}
	config := s.Store.loadAisleSearch(frame, digest, t.serial)
	if config == nil {
		return
	}
	room, err := s.Store.Frame(frame)
	if err != nil || room.LocalizationGeometry == nil || !strings.EqualFold(room.LocalizationGeometry.Frame, frame) || !matchesAisleGeometry(room.LocalizationGeometry, config.Profile) {
		return
	}
	fit, ok := fitDisplayAisle(r, config.Profile)
	if !ok || !closeDisplayPose(config.Reference, fit, .55, 8) || !insideTrackedAisle(fit, config.Profile) {
		return
	}
	witness := observedScene(ctx, r)
	if !matchScene(config.Appearance, witness) {
		return
	}
	candidate := aisleSearchCandidate{frame: frame, digest: digest, scan: sha256.Sum256(r.DisplayScan.Occupancy), at: r.DisplayObserved, camera: r.DisplayCameraReceived, fit: fit, odom: displayScanOdometry(r)}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.confirmAisleSearch(config, candidate, time.Now())
}

func (t *go2DisplayTrack) confirmAisleSearch(cfg *aisleSearch, c aisleSearchCandidate, now time.Time) {
	if t.anchor != nil || t.token(c.frame, c.digest, now) == "" || !sitenav.Fresh(c.at, now) || !sitenav.Fresh(c.camera, now) || !closeDisplayPose(c.odom, t.latest.roomGo2Pose, .06, 3) {
		return
	}
	c.epoch = t.stationaryID
	p := t.searchCandidate
	if p != nil && !c.at.After(p.at) {
		return
	}
	if p == nil || p.epoch != c.epoch || p.frame != c.frame || p.digest != c.digest || c.at.Sub(p.at) > 15*time.Second || !closeDisplayPose(p.fit, c.fit, .20, 4) || !closeDisplayPose(p.odom, c.odom, .06, 3) {
		t.searchCandidate = &c
		return
	}
	if c.at.Sub(p.at) < 500*time.Millisecond || !c.camera.After(p.camera) || p.scan == c.scan {
		return
	}
	t.anchor = &displayAnchor{frame: c.frame, digest: c.digest, method: "assisted_lidar_odometry", room: c.fit, odom: c.odom, aisle: &cfg.Profile, checked: c.at}
	t.searchCandidate = nil
	t.lockStationary(cfg.Appearance, now)
}
