package main

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats"
	"github.com/wendylabsinc/wendy/go/internal/agent/hoststats/rosbattery"
	"github.com/wendylabsinc/wendy/go/internal/rtps"
)

// Start collecting before the first device info or top request.
func startRobotTelemetry(ctx context.Context, logger *zap.Logger, configPath string, pool *rtps.Pool, pairedBattery func() *hoststats.Battery) {
	cfg, err := rosbattery.LoadConfig(configPath)
	if err != nil {
		// A malformed config is worth saying out loud, but not worth refusing
		// to start over: carry on with auto-discovery.
		logger.Warn("Reading ROS 2 battery config; using defaults", zap.Error(err))
	}
	if !cfg.Enabled {
		logger.Info("ROS 2 battery monitor disabled by config")
		hoststats.SetFallbackBatterySource(pairedBattery)
		return
	}

	cache := rosbattery.NewCache(time.Now)
	// Info rather than Debug: which interface the monitor settled on, and
	// whether it found a topic at all, are the first things anyone debugging a
	// missing battery needs, and they are cheap — a handful of lines per scan.
	monitor := rosbattery.NewMonitor(cfg, cache, pool, func(format string, args ...any) {
		logger.Info(fmt.Sprintf(format, args...))
	})

	hoststats.SetFallbackBatterySource(func() *hoststats.Battery {
		if b := monitor.Battery(); b != nil {
			return b
		}
		return pairedBattery()
	})
	hoststats.SetSupplementalThermalSource(monitor.ThermalZones)
	go monitor.Run(ctx)
}
