package twin

import (
	"encoding/json"
	"errors"
	"math"

	"github.com/wendylabsinc/wendy/go/internal/twinrobot"
	"github.com/wendylabsinc/wendy/go/internal/twinvision"
	bolt "go.etcd.io/bbolt"
)

// Import an existing viewer calibration for the native Go2 front camera. Use
// the newest measurement for this robot across viewers and headless searches.
func (s *Store) nativeGo2Lens(serial string, measured *twinrobot.NativeGo2Lens) ([9]float64, int32, error) {
	lens, provenance := go2PresetLens, int32(2)
	if measured != nil {
		if measured.MeasuredAt <= 0 || math.IsNaN(measured.MeasuredAt) || math.IsInf(measured.MeasuredAt, 0) {
			return lens, provenance, errors.New("invalid Go2 lens measurement date")
		}
		if err := twinvision.ValidateLens(measured.Values, 1280, 720); err != nil {
			return lens, provenance, err
		}
	}
	err := s.controllerHistory(measured != nil, func(tx *bolt.Tx) error {
		name := []byte("go2-native-lenses-v1")
		b := tx.Bucket(name)
		var saved twinrobot.NativeGo2Lens
		if b != nil {
			if data := b.Get([]byte(serial)); data != nil {
				if err := json.Unmarshal(data, &saved); err != nil {
					return err
				}
				lens, provenance = saved.Values, 1
			}
		}
		if measured == nil || saved.MeasuredAt >= measured.MeasuredAt {
			return nil
		}
		b, err := tx.CreateBucketIfNotExists(name)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(measured)
		if err != nil {
			return err
		}
		lens, provenance = measured.Values, 1
		return b.Put([]byte(serial), raw)
	})
	return lens, provenance, err
}
