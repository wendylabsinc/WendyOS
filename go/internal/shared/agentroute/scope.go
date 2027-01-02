package agentroute

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// Scope belongs to one foreground account generation. Its zero value is
// ready. Call Close before replacing the generation or changing accounts.
type Scope struct {
	devices       grpcclient.ConnectionPool
	mu            sync.Mutex
	closed        bool
	deviceAliases map[string]string
}

func (g *Scope) Close() {
	g.mu.Lock()
	g.closed = true
	g.deviceAliases = nil
	g.mu.Unlock()
	g.devices.Close()
}

// Connect shares a channel for one credential snapshot and authenticated
// identity. A stale handle requests a replacement without closing peers.
func (g *Scope) Connect(ctx context.Context, auth *config.AuthConfig, target string, stale *grpcclient.AgentConnection, dial func(context.Context) (*grpcclient.AgentConnection, error)) (*grpcclient.AgentConnection, error) {
	key, err := ConnectionKey(auth, target)
	if err != nil {
		return nil, err
	}
	if stale != nil {
		return g.devices.Refresh(ctx, key, stale, dial)
	}
	return g.devices.Acquire(ctx, key, dial)
}

func ConnectionKey(auth *config.AuthConfig, target string) (string, error) {
	credentials, err := json.Marshal(auth.Certificates)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\x00%s\x00%x\x00%s", auth.Name, auth.CloudGRPC, sha256.Sum256(credentials), target), nil
}

// Remember binds a selector to its verified identity in the current scope.
func (g *Scope) Remember(auth *config.AuthConfig, selector, identity string) {
	alias, err := ConnectionKey(auth, selector)
	if err != nil {
		return
	}
	key, err := ConnectionKey(auth, identity)
	if err != nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	if g.deviceAliases == nil {
		g.deviceAliases = make(map[string]string)
	}
	g.deviceAliases[alias] = key
}

// Lookup recovers an earlier authenticated channel even when the Cloud
// roster is unavailable. Never infer the device principal from an asset ID.
func (g *Scope) Lookup(ctx context.Context, auth *config.AuthConfig, selector string) (*grpcclient.AgentConnection, error) {
	alias, err := ConnectionKey(auth, selector)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	key, closed := g.deviceAliases[alias], g.closed
	g.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	if key == "" {
		return nil, nil
	}
	return g.devices.Lookup(ctx, key)
}
