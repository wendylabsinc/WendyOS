package discovery

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/models"
)

// CollectTargets merges LAN and USB discoveries with optional Lite and mesh
// providers. A broken local discovery backend reports a partial result even
// when a USB or authenticated mesh peer remains available.
func CollectTargets(ctx context.Context, options StreamOptions, liteScan func(context.Context) ([]models.ExternalDevice, error), meshSnapshot func(context.Context) []Target) ([]Target, error) {
	var devices []models.LANDevice
	var lite []models.ExternalDevice
	var err, liteErr error
	backend := make(chan error, 1)
	notify := options.OnBackendError
	options.OnBackendError = func(e error) {
		if notify != nil {
			notify(e)
		}
		select {
		case backend <- e:
		default:
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { devices, err = CollectLAN(ctx, options, 5*time.Second) })
	if liteScan != nil {
		wg.Go(func() { lite, liteErr = liteScan(ctx) })
	}
	wg.Wait()
	result := make([]Target, 0, len(devices)+len(lite))
	for _, d := range devices {
		result = append(result, LANTarget(d))
	}
	for _, d := range lite {
		if d.ConnectionInfo["needsInstall"] != "true" {
			result = append(result, LiteTarget(d))
		}
	}
	if meshSnapshot != nil {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		seen := make(map[string]bool, len(result))
		for _, d := range result {
			seen[d.Selector] = true
		}
		for _, d := range meshSnapshot(probe) {
			if !seen[d.Selector] {
				result = append(result, d)
				seen[d.Selector] = true
			}
		}
	}
	var issue error
	select {
	case issue = <-backend:
	default:
	}
	if len(result) == 0 {
		issue = errors.Join(issue, err, liteErr)
	}
	return MergeTargets(result), issue
}
