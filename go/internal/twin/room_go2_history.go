package twin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
)

// A historical pin is only returned as last_known. The robot controller and
// room matcher never read this file or use it to create a fresh observation.
type roomGo2LastKnown struct {
	Pose     roomGo2Pose `json:"pose"`
	Observed float64     `json:"observed_at"`
	Method   string      `json:"method"`
}

func (s *Store) go2History(out roomGo2Reading, now time.Time) *roomGo2LastKnown {
	key := sha256.Sum256([]byte(strings.ToLower(out.Frame) + "\x00" + out.Digest + "\x00" + out.Serial))
	path := filepath.Join(s.directory, hex.EncodeToString(key[:])+".go2-last-known")
	s.mu.Lock()
	defer s.mu.Unlock()
	var previous roomGo2LastKnown
	at := float64(now.UnixMilli()) / 1000
	if data, err := os.ReadFile(path); err == nil && len(data) < 1024 {
		if json.Unmarshal(data, &previous) != nil || previous.Observed > at {
			previous = roomGo2LastKnown{}
		}
	}
	if out.Status == "located" && out.Pose != nil && out.Source == "physical" && out.Observed > previous.Observed && out.Observed <= at && out.Expires > at {
		row := roomGo2LastKnown{*out.Pose, out.Observed, out.Method}
		// Avoid writing to flash on every poll of a parked robot.
		elapsed := row.Observed - previous.Observed
		if previous.Observed == 0 || elapsed >= 30 || (elapsed >= 2 && !closeDisplayPose(row.Pose, previous.Pose, .05, 2)) {
			data, err := json.Marshal(row)
			if err == nil {
				err = atomicfile.Write(path, data, 0600)
			}
			if err != nil {
				log.Printf("could not save last known Go2 position: %v", err)
			}
		}
		return &row
	}
	if previous.Observed <= 0 || previous.Method == "" {
		return nil
	}
	return &previous
}
