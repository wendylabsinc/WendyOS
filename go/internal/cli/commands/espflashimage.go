//go:build darwin || linux || windows

package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/litefirmware"

type EspFlashImage = litefirmware.Image

func LoadEspFlashImage(path string) (*EspFlashImage, error) { return litefirmware.Load(path) }
func NewEspFlashImage(data []byte) *EspFlashImage           { return litefirmware.NewImage(data) }
