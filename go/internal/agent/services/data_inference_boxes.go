package services

import (
	"github.com/wendylabsinc/wendy/go/internal/agent/data"
	"github.com/wendylabsinc/wendy/go/internal/agent/inference"
)

// addPicture puts the scored picture into a prediction record's attributes:
// its width and height in pixels, and each detection's box normalised against
// it as box_norm, next to the pixel box. A picture of unknown size adds
// neither, and the detections keep only their pixel boxes.
func addPicture(attributes map[string]any, detections []inference.Detection, width, height int) []data.PictureDetection {
	recorded := make([]data.PictureDetection, 0, len(detections))
	for _, d := range detections {
		p := data.PictureDetection{Label: d.Label, Score: d.Score, Box: d.Box, Mask64: d.Mask64}
		if norm, ok := normalisedBox(d.Box, width, height); ok {
			p.BoxNorm = &norm
		}
		recorded = append(recorded, p)
	}
	attributes["detections"] = recorded
	if width > 0 && height > 0 {
		attributes["width"], attributes["height"] = width, height
	}
	return recorded
}

// normalisedBox clamps a corner box in pixels of a width by height picture to
// the picture and divides it by the picture's size. It is false for a picture
// of unknown size, and for a box with no area inside the picture.
func normalisedBox(box [4]float64, width, height int) ([4]float32, bool) {
	if width <= 0 || height <= 0 {
		return [4]float32{}, false
	}
	w, h := float64(width), float64(height)
	clamp := func(v, hi float64) float64 { return min(max(v, 0), hi) }
	x1, y1 := clamp(box[0], w), clamp(box[1], h)
	x2, y2 := clamp(box[2], w), clamp(box[3], h)
	if x2 <= x1 || y2 <= y1 {
		return [4]float32{}, false
	}
	return [4]float32{float32(x1 / w), float32(y1 / h), float32(x2 / w), float32(y2 / h)}, true
}
