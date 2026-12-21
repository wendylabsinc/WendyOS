package appconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

type DiscoveryScope uint8

const (
	DiscoveryWendyNet DiscoveryScope = 1 << iota
	DiscoveryCloud
	DiscoveryHost
	DiscoveryPeers = DiscoveryWendyNet | DiscoveryCloud
)

var dnsServiceType = regexp.MustCompile(`^_[a-z0-9][a-z0-9-]{0,14}\._(tcp|udp)$`)

type PublishRule struct {
	GenerateService bool     `json:"generateService,omitempty"`
	Service         string   `json:"service"`
	ContainerPort   uint16   `json:"containerPort,omitempty"`
	ExternalPort    uint16   `json:"externalPort,omitempty"`
	Expose          []string `json:"expose,omitempty"`
	BindAddress     string   `json:"bindAddress,omitempty"`
	// transport limits a "*" rule to one protocol; set only for legacy mesh.
	transport string
}

type BrowseRule struct {
	Service string   `json:"service"`
	Sources []string `json:"sources,omitempty"`
}

func decodeNetworkRule(data []byte, dst any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("expected a network rule object")
	}
	for key, value := range fields {
		if bytes.Equal(value, []byte("null")) {
			switch strings.ToLower(key) {
			case "containerport", "externalport", "container", "host", "expose", "sources", "bindaddress", "protocol", "generateservice":
				return fmt.Errorf("%s cannot be null", key)
			}
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func (r *PublishRule) UnmarshalJSON(data []byte) error {
	type rule PublishRule
	var fields struct {
		rule
		ContainerPort *uint16 `json:"containerPort"`
		ExternalPort  *uint16 `json:"externalPort"`
	}
	if err := decodeNetworkRule(data, &fields); err != nil {
		return err
	}
	*r = PublishRule(fields.rule)
	if fields.ContainerPort != nil {
		if *fields.ContainerPort == 0 {
			return fmt.Errorf("containerPort must be 1 through 65535")
		}
		r.ContainerPort = *fields.ContainerPort
	}
	if fields.ExternalPort != nil {
		if *fields.ExternalPort == 0 {
			return fmt.Errorf("externalPort must be 1 through 65535")
		}
		r.ExternalPort = *fields.ExternalPort
	}
	return nil
}

func (r *BrowseRule) UnmarshalJSON(data []byte) error {
	type rule BrowseRule
	return decodeNetworkRule(data, (*rule)(r))
}

func discoveryScope(values []string) (DiscoveryScope, error) {
	if values == nil {
		return DiscoveryPeers, nil
	}
	var scope DiscoveryScope
	for _, value := range values {
		var target DiscoveryScope
		switch value {
		case "wendy-net":
			target = DiscoveryWendyNet
		case "cloud":
			target = DiscoveryCloud
		case "host":
			target = DiscoveryHost
		default:
			return 0, fmt.Errorf("invalid network target %q", value)
		}
		if scope&target != 0 {
			return 0, fmt.Errorf("duplicate network target %q", value)
		}
		scope |= target
	}
	if scope == 0 {
		return 0, fmt.Errorf("select at least one network target")
	}
	return scope, nil
}

func validateExposure(targets []string, bind string) error {
	scope, err := discoveryScope(targets)
	if err != nil || bind == "" {
		return err
	}
	if scope&DiscoveryHost == 0 {
		return fmt.Errorf("bindAddress must be a host IP address for host exposure")
	}
	_, err = HostBindAddress(bind)
	return err
}

// HostBindAddress resolves the default and normalizes literal bind addresses.
func HostBindAddress(bind string) (netip.Addr, error) {
	if bind == "" {
		return netip.IPv6Unspecified(), nil
	}
	ip, err := netip.ParseAddr(bind)
	if err != nil || ip.IsMulticast() || ip.Zone() != "" && (!ip.Is6() || ip.Is4In6() || !ip.IsLinkLocalUnicast()) {
		return netip.Addr{}, fmt.Errorf("bindAddress must be a unicast or wildcard IP address")
	}
	ip = ip.Unmap()
	if ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == "" {
		return netip.Addr{}, fmt.Errorf("an IPv6 link-local bindAddress requires an interface zone")
	}
	return ip, nil
}

func (p PortMapping) Scope() DiscoveryScope {
	scope, _ := discoveryScope(p.Expose)
	return scope
}

func (r PublishRule) Scope() DiscoveryScope {
	scope, _ := discoveryScope(r.Expose)
	return scope
}

func (r BrowseRule) Scope() DiscoveryScope {
	scope, _ := discoveryScope(r.Sources)
	return scope
}

// ServiceDiscoveryPolicy belongs to one isolated app network.
type ServiceDiscoveryPolicy struct {
	Browse  []BrowseRule  `json:"browse,omitempty"`
	Publish []PublishRule `json:"publish,omitempty"`
}

func (p ServiceDiscoveryPolicy) BrowseAllowed(serviceType string, scope DiscoveryScope) bool {
	for _, rule := range p.Browse {
		if (rule.Service == "*" || rule.Service == serviceType) && rule.Scope()&scope != 0 {
			return true
		}
	}
	return false
}

func (p ServiceDiscoveryPolicy) Publication(serviceType string, port uint16, scope DiscoveryScope) (external uint16, bind string, allowed bool) {
	for _, rule := range p.Publish {
		if rule.Scope()&scope != 0 && (rule.Service == "*" || rule.Service == serviceType) &&
			(rule.ContainerPort == 0 || rule.ContainerPort == port) &&
			(rule.transport == "" || strings.HasSuffix(serviceType, "._"+rule.transport)) {
			external = rule.ExternalPort
			if external == 0 {
				external = port
			}
			return external, rule.BindAddress, true
		}
	}
	return 0, "", false
}

func (p ServiceDiscoveryPolicy) HasScope(scope DiscoveryScope) bool {
	for _, rule := range p.Browse {
		if rule.Scope()&scope != 0 {
			return true
		}
	}
	for _, rule := range p.Publish {
		if rule.Scope()&scope != 0 {
			return true
		}
	}
	return false
}

func validateDiscoveryRules(p ServiceDiscoveryPolicy) error {
	if len(p.Browse)+len(p.Publish) > 64 {
		return fmt.Errorf("at most 64 network discovery rules are allowed")
	}
	validType := func(service string) bool { return service == "*" || dnsServiceType.MatchString(service) }
	for _, rule := range p.Browse {
		if !validType(rule.Service) {
			return fmt.Errorf("invalid DNS-SD service type %q", rule.Service)
		}
		if _, err := discoveryScope(rule.Sources); err != nil {
			return err
		}
	}
	for i, rule := range p.Publish {
		if !validType(rule.Service) {
			return fmt.Errorf("invalid DNS-SD service type %q", rule.Service)
		}
		if rule.GenerateService && (rule.Service == "*" || rule.ContainerPort == 0) {
			return fmt.Errorf("generateService requires a specific service type and containerPort")
		}
		if err := validateExposure(rule.Expose, rule.BindAddress); err != nil {
			return err
		}
		bind, _ := HostBindAddress(rule.BindAddress)
		for _, other := range p.Publish[:i] {
			shared := rule.Scope() & other.Scope()
			otherBind, _ := HostBindAddress(other.BindAddress)
			if shared != 0 && (rule.Service == "*" || other.Service == "*" || rule.Service == other.Service) &&
				(rule.ContainerPort == 0 || other.ContainerPort == 0 || rule.ContainerPort == other.ContainerPort) &&
				(rule.ExternalPort != other.ExternalPort || shared&DiscoveryHost != 0 && bind != otherBind) {
				return fmt.Errorf("overlapping network publish rules disagree for %q", rule.Service)
			}
		}
	}
	return nil
}

// MarshalJSON also writes "host" and "container", the only keys agents
// released before externalPort and containerPort read.
func (p PortMapping) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Host          uint16   `json:"host"`
		Container     uint16   `json:"container"`
		ExternalPort  uint16   `json:"externalPort"`
		ContainerPort uint16   `json:"containerPort"`
		Protocol      string   `json:"protocol,omitempty"`
		Expose        []string `json:"expose,omitempty"`
		BindAddress   string   `json:"bindAddress,omitempty"`
	}{p.Host, p.Container, p.Host, p.Container, p.Protocol, p.Expose, p.BindAddress})
}

func (p *PortMapping) UnmarshalJSON(data []byte) error {
	var fields struct {
		ContainerPort *uint16  `json:"containerPort"`
		ExternalPort  *uint16  `json:"externalPort"`
		Container     *uint16  `json:"container"`
		Host          *uint16  `json:"host"`
		Protocol      string   `json:"protocol"`
		Expose        []string `json:"expose"`
		BindAddress   string   `json:"bindAddress"`
	}
	if err := decodeNetworkRule(data, &fields); err != nil {
		return err
	}
	container, external := fields.ContainerPort, fields.ExternalPort
	if container == nil {
		container = fields.Container
	} else if fields.Container != nil && *fields.Container != *container {
		return fmt.Errorf("container and containerPort disagree")
	}
	if external == nil {
		external = fields.Host
	} else if fields.Host != nil && *fields.Host != *external {
		return fmt.Errorf("host and externalPort disagree")
	}
	if container == nil || *container == 0 || external != nil && *external == 0 {
		return fmt.Errorf("network ports must be 1 through 65535")
	}
	*p = PortMapping{Host: *container, Container: *container, Protocol: fields.Protocol, Expose: fields.Expose, BindAddress: fields.BindAddress}
	if external != nil {
		p.Host = *external
	}
	return nil
}

// UsesDiscoveryRules reports whether a network entitlement uses publish,
// browse, expose or bindAddress, which agents without
// ServiceDiscoveryFeature do not apply.
func (e Entitlement) UsesDiscoveryRules() bool {
	if len(e.Publish) != 0 || len(e.Browse) != 0 {
		return true
	}
	for _, port := range e.Ports {
		if port.Expose != nil || port.BindAddress != "" {
			return true
		}
	}
	return false
}

// DiscoveryPolicy is the policy the agent enforces. A deprecated mesh network
// that uses no discovery rules keeps the discovery it had before rules
// existed: mapped ports are published to Wendy Net, and Wendy Net and the
// host LAN are browsed.
func (e Entitlement) DiscoveryPolicy() ServiceDiscoveryPolicy {
	policy := e.ServiceDiscoveryPolicy
	if e.Mode != "mesh" || e.UsesDiscoveryRules() {
		return policy
	}
	policy.Browse = []BrowseRule{{Service: "*", Sources: []string{"wendy-net", "host"}}}
	for _, port := range e.Ports {
		if port.Scope()&DiscoveryWendyNet == 0 {
			continue
		}
		transport := port.Protocol
		if transport == "" {
			transport = "tcp"
		}
		policy.Publish = append(policy.Publish, PublishRule{Service: "*", ContainerPort: port.Container,
			ExternalPort: port.Host, Expose: []string{"wendy-net"}, transport: transport})
	}
	return policy
}
