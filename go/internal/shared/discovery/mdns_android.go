//go:build android

package discovery

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/androidhost"
)

func mdnsStreamBackend(ctx context.Context, serviceType string, emit func(MDNSService)) error {
	var id int64
	if err := androidhost.Call("mdns.start", map[string]any{"type": serviceType}, &id); err != nil {
		return err
	}
	defer androidhost.Call("mdns.stop", map[string]any{"id": id}, nil)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	reported := false
	for {
		var rows []MDNSService
		if err := androidhost.Call("mdns.snapshot", map[string]any{"id": id}, &rows); err != nil {
			return err
		}
		// Android returns null until NsdManager confirms discovery started.
		if rows != nil && !reported {
			reportMDNSBrowseReady(ctx, nil)
			reported = true
		}
		for _, row := range rows {
			emit(row)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
