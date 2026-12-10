package twinvision

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os/exec"
	"time"
)

// DecodeGo2Keyframe returns native 1280x720 luma from a single Annex-B IDR.
func DecodeGo2Keyframe(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > 2<<20 {
		return nil, errors.New("invalid Go2 keyframe size")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/local/bin/wendy-go2-luma")
	cmd.Stdin = bytes.NewReader(data)
	gray, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	if len(gray) != 1280*720 {
		return nil, errors.New("invalid Go2 luma plane")
	}
	return gray, nil
}

// DecodeGo2JPEG keeps chroma for object descriptions that depend on colour.
func DecodeGo2JPEG(ctx context.Context, data []byte) ([]byte, error) {
	planes, err := go2ColourPlanes(ctx, data)
	if err != nil {
		return nil, err
	}
	return go2JPEG(planes)
}

// Earlier bundled workers accept the color-plane argument but return only
// measured luma. A display can show that image; color-dependent recognition
// continues to use DecodeGo2JPEG and requires the complete chroma planes.
func DecodeGo2PreviewJPEG(ctx context.Context, data []byte) ([]byte, error) {
	planes, err := go2ColourPlanes(ctx, data)
	if err != nil {
		return nil, err
	}
	return go2PreviewJPEG(planes)
}

func go2ColourPlanes(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > 2<<20 {
		return nil, errors.New("invalid Go2 keyframe size")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/local/bin/wendy-go2-luma", "--i420")
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Output()
}

func go2PreviewJPEG(planes []byte) ([]byte, error) {
	if len(planes) != 1280*720 {
		return go2JPEG(planes)
	}
	frame := &image.Gray{Pix: planes, Stride: 1280, Rect: image.Rect(0, 0, 1280, 720)}
	var out bytes.Buffer
	err := jpeg.Encode(&out, frame, &jpeg.Options{Quality: 85})
	return out.Bytes(), err
}

func go2JPEG(planes []byte) ([]byte, error) {
	const pixels = 1280 * 720
	if len(planes) != pixels*3/2 {
		return nil, errors.New("invalid Go2 colour planes")
	}
	frame := &image.YCbCr{Y: planes[:pixels], Cb: planes[pixels : pixels+pixels/4], Cr: planes[pixels+pixels/4:], YStride: 1280, CStride: 640, SubsampleRatio: image.YCbCrSubsampleRatio420, Rect: image.Rect(0, 0, 1280, 720)}
	var out bytes.Buffer
	err := jpeg.Encode(&out, frame, &jpeg.Options{Quality: 85})
	return out.Bytes(), err
}
