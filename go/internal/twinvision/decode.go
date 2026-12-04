package twinvision

import (
	"bytes"
	"context"
	"errors"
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
