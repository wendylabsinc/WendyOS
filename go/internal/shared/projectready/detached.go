package projectready

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// Endpoint is one reachable HTTP service exposed by a started application.
type Endpoint struct {
	App string `json:"app"`
	URL string `json:"url"`
}

// Detached describes a successful start without a readiness check.
type Detached struct {
	Status    string     `json:"status"`
	App       string     `json:"app"`
	Device    string     `json:"device"`
	Readiness string     `json:"readiness"`
	URL       string     `json:"url,omitempty"`
	Endpoints []Endpoint `json:"endpoints"`
}

// Receipt omits the CLI device selector and retains the endpoint array even
// when this host has no known route.
func (result Detached) Receipt() (deploy.Receipt, error) {
	endpoints, err := json.Marshal(result.Endpoints)
	if err != nil {
		return deploy.Receipt{}, err
	}
	return deploy.Receipt{Status: result.Status, App: result.App, Readiness: result.Readiness, URL: result.URL, Endpoints: endpoints}, nil
}

// Started collects endpoint metadata without performing readiness probes or
// launching hooks. The second result flags a cloud device without a local
// route. The optional warning handler receives nonfatal routing errors.
func (r Routes) Started(ctx context.Context, conn *grpcclient.AgentConnection, appID string, warn func(error), configs ...*appconfig.AppConfig) (Detached, bool) {
	if warn == nil {
		warn = func(error) {}
	}
	result := Detached{
		Status: "started", App: appID, Device: conn.Addr,
		Readiness: NotChecked, Endpoints: []Endpoint{},
	}
	if result.Device == "" {
		result.Device = conn.Host
	}
	// Bound best-effort routing lookups independently of app boot time.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	name, err := r.VMName(conn)
	if conn.SimulatorName != "" {
		result.Device = "vm:" + conn.SimulatorName
	}
	if name != "" {
		result.Device = "vm:" + name
	}
	// cloudNoRoute: a cloud device this machine has no Wendy Mesh route to.
	cloudNoRoute := false
	if err != nil {
		warn(err)
	} else {
		host := conn.Host
		if name != "" {
			host = "127.0.0.1"
		} else if conn.Reconnect != nil {
			// A cloud tunnel's name or private interface IP is not a host route.
			host = r.ActiveMeshHost(ctx, conn)
			cloudNoRoute = host == ""
		}
		seen := map[string]bool{}
		for _, cfg := range configs {
			for _, candidate := range r.detachedAppURLs(cfg, host) {
				if name != "" {
					candidate, err = r.mappedVMAppURL(ctx, name, candidate)
					if err != nil {
						warn(err)
						continue
					}
				}
				if seen[candidate] {
					continue
				}
				seen[candidate] = true
				result.Endpoints = append(result.Endpoints, Endpoint{App: cfg.ContainerName(), URL: candidate})
			}
		}
	}
	if len(result.Endpoints) != 0 {
		result.URL = result.Endpoints[0].URL
	}
	return result, cloudNoRoute
}

// HTTP entitlements and an explicit hostname-based openURL describe web
// endpoints. A bare TCP readiness port alone need not speak HTTP.
func (r Routes) detachedAppURLs(cfg *appconfig.AppConfig, host string) []string {
	if cfg == nil || host == "" || strings.HasPrefix(host, "unix:") {
		return nil
	}
	// URLSafeHost also unmaps IPv4-mapped addresses for hook expansion.
	// Normalize the comparison and entitlement URLs to the same host.
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		host = ip.To4().String()
	}
	var urls []string
	if cfg.Hooks != nil && cfg.Hooks.PostStart != nil {
		hookURL := cfg.Hooks.PostStart.OpenURL
		if strings.Contains(hookURL, "WENDY_HOSTNAME") {
			candidate := r.Expand(hookURL, URLSafeHost(host), cfg.AppID, cfg.ServiceName)
			if u, err := url.Parse(candidate); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() == host && u.User == nil {
				urls = append(urls, candidate)
			}
		}
	}
	for _, e := range cfg.Entitlements {
		if e.Type == appconfig.EntitlementHTTP && e.Port > 0 && e.Port <= 65535 {
			u := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(e.Port))}
			urls = append(urls, u.String())
		}
	}
	return urls
}

// Read the live QEMU listener; never invent a same-port URL from guest
// configuration, or reuse another VM's listener on the developer's machine.
func (r Routes) mappedVMAppURL(ctx context.Context, name, candidate string) (string, error) {
	u, err := url.Parse(candidate)
	if err != nil {
		return "", err
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil {
			return "", err
		}
	}
	hostPort, err := r.VMPort(ctx, name, port)
	if err != nil {
		return "", err
	}
	if hostPort == 0 {
		return "", fmt.Errorf("VM %q has no loopback forward for guest TCP port %d", name, port)
	}
	u.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort))
	return u.String(), nil
}
