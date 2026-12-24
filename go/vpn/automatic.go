package vpn

import (
	"context"
	"errors"
	"net"
	"reflect"
	"sort"
	"sync"
	"time"
)

// Candidate is a member of an authenticated device directory.
type Candidate struct {
	Selector, Name  string
	Metric          uint32
	InternetSharing bool
}

// Transport owns the selected routes for a single data relay.
type Transport interface {
	Dial(context.Context, string, uint16) (net.Conn, error)
	Probe(context.Context, string) error
	Close()
}

// Automatic keeps a stable control listener while refreshing devices and gateways.
// The control listener lives for the entire VPN session. Data relays can be
// replaced without losing the extension's ability to recover after donor loss.
type Automatic struct {
	mu           sync.Mutex
	control      *Relay
	relay        *Relay
	probes       Transport
	internet     *Internet
	cfg          Config
	routes       []Route
	gateway      string
	newTransport func([]Route) Transport
	retry        map[string]time.Time
	discover     func(context.Context) ([]Candidate, error)
	open         func(context.Context, string) (*Internet, error)
}

// NewAutomatic starts the control relay. Discovery returns an error while the
// directory is unavailable so a temporary outage preserves the previous routes.
// Each newTransport call owns an independent data session until Close.
func NewAutomatic(discover func(context.Context) ([]Candidate, error), open func(context.Context, string) (*Internet, error), newTransport func([]Route) Transport) (*Automatic, Config, error) {
	if discover == nil || open == nil || newTransport == nil {
		return nil, Config{}, errors.New("automatic VPN requires discovery, gateway and transport callbacks")
	}
	a := &Automatic{discover: discover, open: open, newTransport: newTransport, retry: map[string]time.Time{}}
	control, cfg, err := NewRelay(nil, nil, nil)
	if err != nil {
		return nil, Config{}, err
	}
	a.control = control
	control.SetRefresh(a.refresh)
	cfg.Gateway = "auto"
	return a, cfg, nil
}

func (a *Automatic) refresh(ctx context.Context, online bool) (Config, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	scan, cancel := context.WithTimeout(ctx, 4*time.Second)
	directory, err := a.discover(scan)
	cancel()
	routes := a.routes
	var candidates []Candidate
	if err == nil {
		routes = []Route{}
		for _, device := range directory {
			routes = append(routes, Route{Selector: device.Selector, Name: device.Name})
			if device.InternetSharing {
				candidates = append(candidates, device)
			}
		}
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Selector < routes[j].Selector })
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Metric != candidates[j].Metric {
			return candidates[i].Metric < candidates[j].Metric
		}
		return candidates[i].Selector < candidates[j].Selector
	})
	healthy := a.internet != nil && !a.internet.Closed()
	// Retain a working uplink until normal internet returns. Metric jitter must
	// not interrupt existing connections by moving their public source address.
	change := a.relay == nil || !reflect.DeepEqual(routes, a.routes) || (online && a.internet != nil) || (!online && a.internet != nil && !healthy)
	if !online && a.internet == nil {
		for _, candidate := range candidates {
			if !time.Now().Before(a.retry[candidate.Selector]) {
				change = true
				break
			}
		}
	}
	if !change {
		return a.cfg, nil
	}
	previous := a.gateway
	if a.internet != nil && !healthy {
		a.retry[previous] = time.Now().Add(30 * time.Second)
	}
	a.closeData()
	a.gateway = ""
	if !online {
		// Prefer the previous healthy donor when only the device directory changed.
		if healthy {
			sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Selector == previous && candidates[j].Selector != previous })
		}
		attempts := 0
		for _, candidate := range candidates {
			if attempts >= 2 || ctx.Err() != nil {
				break
			}
			if time.Now().Before(a.retry[candidate.Selector]) {
				continue
			}
			attempts++
			setup, cancel := context.WithTimeout(ctx, 15*time.Second)
			uplink, err := a.open(setup, candidate.Selector)
			cancel()
			if err != nil {
				a.retry[candidate.Selector] = time.Now().Add(30 * time.Second)
				continue
			}
			a.internet, a.gateway = uplink, candidate.Selector
			break
		}
	}
	probes := a.newTransport(routes)
	relay, cfg, err := NewRelayWithInternet(routes, probes.Dial, probes.Probe, a.internet)
	if err != nil {
		probes.Close()
		if a.internet != nil {
			a.internet.Close()
			a.internet = nil
		}
		return Config{}, err
	}
	a.relay, a.probes, a.routes, a.cfg = relay, probes, append([]Route{}, routes...), cfg
	return cfg, nil
}

func (a *Automatic) closeData() {
	if a.probes != nil {
		a.probes.Close()
		a.probes = nil
	}
	if a.relay != nil {
		a.relay.Close()
		a.relay = nil
	}
	a.internet = nil
}
func (a *Automatic) Close() {
	a.control.Close() // Cancels in-progress discovery and waits for refresh.
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closeData()
}
