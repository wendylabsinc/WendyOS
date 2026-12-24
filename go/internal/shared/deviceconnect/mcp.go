package deviceconnect

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicename"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// ErrNumericDevice prevents a bare Cloud asset ID resolving as an IPv4 address.
var ErrNumericDevice = errors.New("choose a hostname, IP address or Cloud selector instead of a numeric asset ID")

// MCPDevice opens an agent for a tool or a session. Unlike a native app's
// long-lived connection this selection must follow the tool's explicit target.
func (t Transport) MCPDevice(ctx context.Context, device string) (*grpcclient.AgentConnection, error) {
	conn, _, err := t.mcpDevice(ctx, device, false)
	return conn, err
}

// MCPWiFiDevice opens an agent for a single Wi-Fi call. A true unverified
// result marks the first-boot exception. Check conn.UnverifiedPlaintext too
// before disclosing credentials over an ordinary connection.
func (t Transport) MCPWiFiDevice(ctx context.Context, device string) (conn *grpcclient.AgentConnection, unverified bool, err error) {
	return t.mcpDevice(ctx, device, true)
}

func (t Transport) mcpDevice(ctx context.Context, device string, wifi bool) (*grpcclient.AgentConnection, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	// Admin-entitled containers select their local socket even when no target
	// is supplied. Never validate a vestigial device name or probe it for setup.
	if conn, ok, err := Socket(ctx); ok {
		return conn, false, err
	}
	if strings.TrimSpace(device) == "" {
		return nil, false, errors.New("choose a device")
	}
	conn, external, matched, err := t.DialNamed(ctx, device)
	if err != nil {
		return nil, false, err
	}
	if matched {
		if conn != nil {
			return conn, false, nil
		}
		if external != nil {
			return nil, false, fmt.Errorf("%s is a Wendy Lite device; this connection needs a WendyOS agent", external.DisplayName)
		}
		return nil, false, errors.New("selected device has no WendyOS agent")
	}
	if _, numeric := devicename.NumericHost(device); numeric {
		return nil, false, ErrNumericDevice
	}
	addr := Address(device)
	if wifi {
		driver := t.SetupDialer
		if driver == nil {
			driver = agentdial.New()
		}
		conn, handled, err := UnboundSetup(ctx, driver, SetupWiFi, driver.PinKeyForAddr(addr), addr)
		if handled {
			return conn, conn != nil && err == nil, err
		}
	}
	conn, err = t.DialDirect(ctx, addr)
	return conn, false, err
}
