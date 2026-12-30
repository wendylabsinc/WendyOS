package projectready

import (
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// BestIP picks the IP address most likely to be reachable from a
// developer's machine (e.g. to open an app in a browser). IPv4 addresses are
// preferred over IPv6, and interfaces are considered in the order the agent
// reported them. Returns "" when no address is available.
func BestIP(ifaces []*agentpb.NetworkInterface) string {
	var firstAny string
	for _, iface := range ifaces {
		for _, addr := range iface.GetIpAddresses() {
			ip := net.ParseIP(addr)
			if ip == nil {
				continue
			}
			if ip.To4() != nil {
				return addr
			}
			if firstAny == "" {
				firstAny = addr
			}
		}
	}
	return firstAny
}

// isIPv6Literal reports whether host parses as a bare (unbracketed) IPv6
// literal, zone ID included. Hostnames and IPv4 are false.
func isIPv6Literal(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Is6()
}

// URLSafeHost returns host formatted for the authority part of a URL: IPv6
// literals are bracketed, with any zone ID percent-escaped per RFC 6874. IPv4
// and hostnames pass through unchanged. IPv4-mapped IPv6 literals are unmapped
// to plain IPv4 so the result remains URL-safe.
func URLSafeHost(host string) string {
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if addr.Is4In6() {
		return addr.Unmap().String()
	}
	if !addr.Is6() {
		return host
	}
	return "[" + strings.ReplaceAll(host, "%", "%25") + "]"
}

// ReachableURL builds a browser-openable URL for a freshly started app,
// using a routable device IP instead of the (often unresolvable) .local
// hostname that `wendy run` otherwise reports.
//
// When the app configures a postStart openURL that references the device
// hostname, that template is reused verbatim (scheme, port, and path) with the
// IP swapped in, so the printed URL matches what the browser hook opens.
// Otherwise, an HTTP entitlement's presentation port is preferred over the
// readiness TCP port. This keeps the URL users see/open independent from the
// port the CLI probes (for example, probe an admin port on 9000 but present
// the public UI on 8080). Returns "" when no reachable URL can be derived.
func (r Routes) ReachableURL(hookURL, appID, serviceName, deviceIP string, httpPort int, readiness *appconfig.ReadinessConfig) string {
	if deviceIP == "" {
		return ""
	}
	if hookURL != "" && strings.Contains(hookURL, "WENDY_HOSTNAME") {
		return r.Expand(hookURL, URLSafeHost(deviceIP), appID, serviceName)
	}
	if httpPort != 0 {
		return "http://" + net.JoinHostPort(deviceIP, strconv.Itoa(httpPort))
	}
	if readiness != nil && readiness.TCPSocket != nil && readiness.TCPSocket.Port != 0 {
		return "http://" + net.JoinHostPort(deviceIP, strconv.Itoa(readiness.TCPSocket.Port))
	}
	return ""
}

// HTTPPort returns the port declared by an `http` entitlement, if
// the app has one.
func HTTPPort(entitlements []appconfig.Entitlement) (int, bool) {
	for _, e := range entitlements {
		if e.Type == appconfig.EntitlementHTTP && e.Port > 0 {
			return e.Port, true
		}
	}
	return 0, false
}

// Readiness returns appCfg.Readiness unchanged when it already
// declares a TCP probe. Otherwise, when the app declares an `http`
// entitlement, it synthesizes a readiness probe on that port (preserving any
// explicit timeoutSeconds) so `wendy run` waits for the declared HTTP port to
// come up before announcing or opening it — an `http` entitlement gets this
// gating without a separate readiness.tcpSocket config.
func Readiness(appCfg *appconfig.AppConfig) *appconfig.ReadinessConfig {
	if appCfg.Readiness != nil && appCfg.Readiness.TCPSocket != nil {
		return appCfg.Readiness
	}
	port, ok := HTTPPort(appCfg.Entitlements)
	if !ok {
		return appCfg.Readiness
	}
	timeout := 0
	if appCfg.Readiness != nil {
		timeout = appCfg.Readiness.TimeoutSeconds
	}
	return &appconfig.ReadinessConfig{
		TCPSocket:      &appconfig.TCPSocketProbe{Port: port},
		TimeoutSeconds: timeout,
	}
}

// Expand resolves Wendy's documented placeholders in s. Both Unix-style
// (${VAR}, $VAR) and Windows-style (%WENDY_*%) forms are accepted for the
// Wendy-provided placeholders, so the same hook string parses identically in
// sh and cmd.exe. Other ${VAR} forms use Getenv when explicitly enabled; raw %VAR%
// forms for non-Wendy variables are left for cmd.exe to expand natively.
//
// serviceName is "" for single-container apps (and the app-level fallback
// hook), which expands WENDY_SERVICE_NAME to the empty string rather than
// leaving it verbatim — the placeholder simply isn't meaningful there.
func (r Routes) Expand(s, hostname, appID, serviceName string) string {
	s = strings.ReplaceAll(s, "%WENDY_HOSTNAME%", hostname)
	s = strings.ReplaceAll(s, "%WENDY_APP_ID%", appID)
	s = strings.ReplaceAll(s, "%WENDY_SERVICE_NAME%", serviceName)
	return os.Expand(s, func(key string) string {
		switch key {
		case "WENDY_HOSTNAME":
			return hostname
		case "WENDY_APP_ID":
			return appID
		case "WENDY_SERVICE_NAME":
			return serviceName
		default:
			if r.Getenv != nil {
				return r.Getenv(key)
			}
			// A project template must not read the embedding process's environment.
			return ""
		}
	})
}
