package meshcatalog

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
)

// LANBrowser reads unsigned DNS-SD from eligible physical links.
type LANBrowser struct {
	cache        *LANCache
	ethernet     bool
	wifi         bool
	mu           sync.RWMutex
	current      []localmesh.PhysicalLANInterface
	publications map[string]LANPublication
	browse       map[string][]string
}

func NewLANBrowser(ethernet, wifi bool) *LANBrowser {
	return &LANBrowser{cache: NewLANCache(), ethernet: ethernet, wifi: wifi, browse: make(map[string][]string)}
}

func (b *LANBrowser) Browse(owner string, types []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(types) == 0 {
		delete(b.browse, owner)
		return
	}
	b.browse[owner] = slices.Clone(types)
}

func (b *LANBrowser) queryTypes(iface localmesh.PhysicalLANInterface, now time.Time) []string {
	b.mu.RLock()
	wanted := make(map[string]bool)
	for _, types := range b.browse {
		for _, typ := range types {
			wanted[typ] = true
		}
	}
	b.mu.RUnlock()
	if wanted["*"] {
		delete(wanted, "*")
		wanted["_services._dns-sd._udp"] = true
		for _, typ := range b.cache.Types(iface, now) {
			wanted[typ] = true
		}
	}
	var result []string
	for typ := range wanted {
		result = append(result, typ)
	}
	slices.Sort(result)
	return result
}

func (b *LANBrowser) Snapshot(now time.Time) []LANService {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	interfaces := append([]localmesh.PhysicalLANInterface(nil), b.current...)
	b.mu.RUnlock()
	observed := b.cache.Snapshot(interfaces, now)
	// The same responder may be heard on Ethernet and Wi-Fi. Publish one
	// DNS-SD RRset while either source lease is live; prefer the cheaper link.
	selected := make(map[string]LANService, len(observed))
	for _, service := range observed {
		key := service.Source.String() + "/" + service.Protocol + "/" + fmt.Sprint(service.Port) + "/" + projectionKey(service.Records[0])
		old, exists := selected[key]
		if !exists || service.Interface.Cost < old.Interface.Cost ||
			service.Interface.Cost == old.Interface.Cost && service.Interface.Index < old.Interface.Index {
			selected[key] = service
		}
	}
	// A dual-stack responder can advertise the same instance and target
	// from either family. Expose one VIP on that link and prefer IPv4 when
	// both families were validated.
	byInstance := make(map[string]LANService, len(selected))
	for _, service := range selected {
		key := fmt.Sprintf("%d/%s/%s", service.Interface.Index, projectionKey(service.Records[0]), projectionKey(service.Records[1]))
		old, exists := byInstance[key]
		if !exists || service.Address.To4() != nil && old.Address.To4() == nil ||
			(service.Address.To4() != nil) == (old.Address.To4() != nil) && service.Address.String() < old.Address.String() {
			byInstance[key] = service
		}
	}
	// The same responder can also be on a second link where only its IPv6
	// address is usable, such as a USB cable. A service that listens on IPv4
	// alone never answers there, so its IPv4 endpoint stands for both.
	hasIPv4 := make(map[string]bool, len(byInstance))
	instance := func(service LANService) string {
		return projectionKey(service.Records[0]) + "/" + projectionKey(service.Records[1])
	}
	for _, service := range byInstance {
		if service.Address.To4() != nil {
			hasIPv4[instance(service)] = true
		}
	}
	result := make([]LANService, 0, len(byInstance))
	for _, service := range byInstance {
		if service.Address.To4() == nil && hasIPv4[instance(service)] {
			continue
		}
		result = append(result, service)
	}
	return result
}
