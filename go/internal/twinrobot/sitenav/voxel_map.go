package sitenav

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"math/bits"

	"github.com/pierrec/lz4/v4"
)

type voxelMetadata struct {
	Width      []int       `json:"width"`
	Size       int         `json:"src_size"`
	Origin     []float64   `json:"origin"`
	Resolution float64     `json:"resolution"`
	Frame      string      `json:"frame_id"`
	Capture    json.Number `json:"stamp"`
}

func parseVoxelPacket(raw []byte, isBinary bool) (voxelMetadata, []byte, error) {
	if len(raw) > 8<<20 {
		return voxelMetadata{}, nil, errors.New("Robot observation is too large.")
	}
	if !isBinary || len(raw) < 4 {
		return voxelMetadata{}, nil, errors.New("Unsupported Go2 LiDAR frame.")
	}
	// Firmware uses either the extended 12-byte header or a 4-byte header.
	// The latter carries JSON length in its first uint16, not a format marker.
	offset, n := 4, int(binary.LittleEndian.Uint16(raw))
	if n == 2 && binary.LittleEndian.Uint16(raw[2:]) == 0 {
		if len(raw) < 12 {
			return voxelMetadata{}, nil, errors.New("Invalid Go2 LiDAR header.")
		}
		offset, n = 12, int(binary.LittleEndian.Uint32(raw[4:]))
	}
	if n < 2 || n > 16384 || n > len(raw)-offset {
		return voxelMetadata{}, nil, errors.New("Invalid Go2 LiDAR header.")
	}
	var envelope struct {
		Topic string        `json:"topic"`
		Data  voxelMetadata `json:"data"`
	}
	if json.Unmarshal(raw[offset:offset+n], &envelope) != nil || envelope.Topic != CloudTopic {
		return voxelMetadata{}, nil, errors.New("Invalid Go2 LiDAR metadata.")
	}
	return envelope.Data, raw[offset+n:], nil
}

func (m voxelMetadata) decode(payload []byte) (VoxelMap, error) {
	if m.Frame != "odom" || m.Size <= 0 || m.Size > 2<<20 || len(m.Origin) != 3 || !finite(m.Resolution) || m.Resolution < .02 || m.Resolution > .10 {
		return VoxelMap{}, errors.New("LiDAR frame, resolution or bounds are unsupported.")
	}
	for _, v := range m.Origin {
		if !finite(v) || math.Abs(v) > 10000 {
			return VoxelMap{}, errors.New("Invalid LiDAR origin.")
		}
	}
	buf := make([]byte, m.Size)
	decoded, err := lz4.UncompressBlock(payload, buf)
	if err != nil || decoded != m.Size {
		return VoxelMap{}, errors.New("Could not decode Go2 LiDAR.")
	}
	voxelMap := VoxelMap{Origin: [3]float64(m.Origin), Resolution: m.Resolution, Occupancy: buf}
	if len(m.Width) == 3 && m.Width[0] == 128 && m.Width[1] == 128 && m.Width[2] == len(buf)/2048 && len(buf)%2048 == 0 {
		voxelMap.CaptureSeconds, _ = m.Capture.Float64()
		voxelMap.CapturePrecision = timestampResolution(m.Capture.String())
	}
	return voxelMap, nil
}

// VoxelMap retains every occupied bit in the original Z-up odometry grid.
type VoxelMap struct {
	// Clock precision is preserved for display registration of measured 128×128 voxel layers.
	CaptureSeconds, CapturePrecision float64
	Origin                           [3]float64
	Resolution                       float64
	Occupancy                        []byte
}

func DecodeVoxelMap(packet []byte, isBinary bool) (VoxelMap, error) {
	m, payload, err := parseVoxelPacket(packet, isBinary)
	if err != nil {
		return VoxelMap{}, err
	}
	return m.decode(payload)
}

func (v VoxelMap) Count() int {
	count := 0
	for _, b := range v.Occupancy {
		count += bits.OnesCount8(b)
	}
	return count
}

// Points iterates occupied coordinates in Unitree bit and axis order.
func (v VoxelMap) Points(yield func(Vertex) bool) {
	for i, b := range v.Occupancy {
		for b != 0 {
			bit := bits.LeadingZeros8(b)
			b &^= 0x80 >> bit
			p := Vertex{
				X: float64((i%16)*8+bit)*v.Resolution + v.Origin[0],
				Y: float64((i%2048)/16)*v.Resolution + v.Origin[1],
				Z: float64(i/2048)*v.Resolution + v.Origin[2],
			}
			if !yield(p) {
				return
			}
		}
	}
}
