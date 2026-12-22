package commands

import (
	"context"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshstatus"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
)

func mobileMeshDiscoveryStream(ctx context.Context) <-chan discovery.LANEvent {
	out := make(chan discovery.LANEvent)
	go func() {
		defer close(out)
		// A foreground app can outlive its operator certificate. Reuse CLI
		// renewal, including serialized OAuth rotation, alongside direct LAN
		// discovery so an offline CA cannot hold up local device browsing.
		// Broker startup reports unusable credentials through mesh status.
		refresh, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, _ = prepareMeshCertificate(refresh, "")
		cancel()
		for event := range meshDiscoveryStream(ctx) {
			select {
			case out <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func DesktopMeshDevices(snapshot sessionbroker.OperatorDirectory) []DesktopDevice {
	return meshstatus.Devices(snapshot)
}
