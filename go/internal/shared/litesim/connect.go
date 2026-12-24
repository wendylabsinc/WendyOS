package litesim

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/managedvm"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

// Connect waits for a Lite guest to answer a protocol ping on its local
// forwarded socket. It returns the route, closing the temporary client.
func Connect(ctx context.Context, name, addr string) (*models.ExternalDevice, error) {
	if err := vm.ValidName(name); err != nil {
		return nil, err
	}
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, err
	}
	// Only the simulator's loopback port may bypass certificate validation.
	if !endpoint.Addr().IsLoopback() || endpoint.Port() == 0 {
		return nil, fmt.Errorf("invalid Lite simulator loopback address %q", addr)
	}
	host, port := endpoint.Addr().String(), strconv.Itoa(int(endpoint.Port()))
	ready, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	for ready.Err() == nil {
		client := liteclient.NewWendyLiteClient()
		// Simulator connections on GitHub-hosted runners can take 4–6 seconds,
		// mostly in the TLS handshake. Leave room for slower runs.
		attempt, cancel := context.WithTimeout(ready, 12*time.Second)
		err = client.ConnectInsecureContext(attempt, addr)
		if err == nil {
			err = client.PingContext(attempt)
		}
		cancel()
		client.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err == nil {
			return &models.ExternalDevice{
				ID: "vm:" + name, DisplayName: name, ProviderKey: "wendy-lite", IsWendyDevice: true,
				ConnectionInfo: map[string]string{"type": "LAN", "ip": host, "port": port},
			}, nil
		}
		if ready.Err() != nil || !managedvm.StillRunning(name) {
			break
		}
		select {
		case <-ready.Done():
		case <-time.After(time.Second):
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("Wendy Lite simulator %q did not become ready: %w%s", name, err, managedvm.ConsoleTail(name))
}
