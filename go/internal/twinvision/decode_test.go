package twinvision

import (
	"bytes"
	"image/jpeg"
	"testing"
)

func TestGo2ColourDecodeKeepsChromaAndRejectsTruncation(t *testing.T) {
	const pixels = 1280 * 720
	raw := make([]byte, pixels*3/2)
	for i := range pixels {
		raw[i] = 76
	}
	for i := pixels; i < pixels+pixels/4; i++ {
		raw[i] = 85
	}
	for i := pixels + pixels/4; i < len(raw); i++ {
		raw[i] = 255
	}
	data, err := go2JPEG(raw)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(100, 100).RGBA()
	if r < 50000 || g > 5000 || b > 5000 {
		t.Fatal("colour lost", r, g, b)
	}
	if _, err = go2JPEG(raw[:len(raw)-1]); err == nil {
		t.Fatal("truncated chroma accepted")
	}
}

func TestGo2PreviewAcceptsMeasuredLumaFromOlderWorkers(t *testing.T) {
	planes := bytes.Repeat([]byte{155}, 1280*720)
	jpg, err := go2PreviewJPEG(planes)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil || img.Bounds().Dx() != 1280 || img.Bounds().Dy() != 720 {
		t.Fatal("preview not full size", err)
	}
	r, g, b, _ := img.At(50, 50).RGBA()
	if r != g || g != b || r>>8 != 155 {
		t.Fatal("incorrect luma", r, g, b)
	}
	if _, err := go2JPEG(planes); err == nil {
		t.Fatal("luma passed as color to object model")
	}
}
