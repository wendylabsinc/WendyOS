//go:build ios

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/native/backend"
	"github.com/wendylabsinc/wendy/go/internal/native/host"
	"github.com/wendylabsinc/wendy/go/internal/native/mobileprofile"
	"github.com/wendylabsinc/wendy/go/meshhost"
	"github.com/wendylabsinc/wendy/go/vpn"
)

var mobileBackend = backend.New(host.Services{})

func platformConfig(cfg vpn.Config) (vpn.Config, error) {
	if !filepath.IsAbs(cfg.BootstrapDirectory) {
		return vpn.Config{}, errors.New("missing shared mobile profile")
	}
	if err := mobileprofile.Prepare(cfg.BootstrapDirectory); err != nil {
		return vpn.Config{}, err
	}
	if err := os.Setenv("WENDY_CONFIG_DIR", cfg.BootstrapDirectory); err != nil {
		return vpn.Config{}, err
	}
	if err := mobileBackend.Initialize(""); err != nil {
		return vpn.Config{}, err
	}
	if err := meshhost.SetActive(context.Background(), true); err != nil {
		return vpn.Config{}, err
	}
	return mobileBackend.StartVPN(cfg.Routes, cfg.Gateway)
}
func stopPlatform() {
	_ = mobileBackend.StopVPN()
	_ = meshhost.SetActive(context.Background(), false)
}
