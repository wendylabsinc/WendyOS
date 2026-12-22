package projectready

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// AgentProbe selects the operator stream when the device is behind a userspace mesh.
func (r Routes) AgentProbe(conn *grpcclient.AgentConnection, hostname string, port int, useHTTP bool) (string, func(context.Context) error, func()) {
	if conn != nil && conn.OperatorMeshTarget.IsValid() && conn.AppDialer != nil {
		dial := func(ctx context.Context, _ string) (net.Conn, error) {
			if port < 1 || port > 65535 {
				return nil, fmt.Errorf("readiness port is outside the TCP range")
			}
			return conn.AppDialer(ctx, uint16(port))
		}
		return deploy.Probe(hostname, port, useHTTP, dial)
	}
	return deploy.Probe(hostname, port, useHTTP, r.Dial)
}

// ProbeTimeout is a readiness probe's deadline: --readiness-timeout
// when set, else wendy.json's timeoutSeconds, else 30 s.
func ProbeTimeout(cfg *appconfig.ReadinessConfig, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if cfg != nil && cfg.TimeoutSeconds > 0 {
		return time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	return 30 * time.Second
}

// CloudHTTPPort selects request-level readiness for an HTTP app
// reached through the Cloud VPN hostname or an operator's authenticated app
// stream. A normal direct LAN TCP probe keeps its connect-only semantics.
func CloudHTTPPort(conn *grpcclient.AgentConnection, appCfg *appconfig.AppConfig, readiness *appconfig.ReadinessConfig, host string) int {
	if conn == nil || readiness == nil || readiness.TCPSocket == nil {
		return 0
	}
	if conn.OperatorMeshTarget.IsValid() && conn.AppDialer != nil {
		port, ok := HTTPPort(appCfg.Entitlements)
		if ok && port == readiness.TCPSocket.Port {
			return port
		}
		return 0
	}
	if conn.Reconnect == nil {
		return 0
	}
	if host == "" || host != conn.MeshHost {
		return 0
	}
	port, ok := HTTPPort(appCfg.Entitlements)
	if !ok || port != readiness.TCPSocket.Port {
		return 0
	}
	return port
}
