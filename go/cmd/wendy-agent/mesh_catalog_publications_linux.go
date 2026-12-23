//go:build linux

package main

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/agent/meshcatalog"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
)

type publicationKey struct {
	id    string
	scope appconfig.DiscoveryScope
}

type catalogPortClaim struct {
	port, container uint16
	bind            string
	hostBind        string
	udp             bool
	mesh            *catalogMesh
	closeHost       func()
	authorized      bool
}

// Owned by the app's bridge loop.
type catalogAppPublications struct {
	manager    *meshCatalogManager
	enrollment *catalogEnrollment
	app        catalogApp
	claims     map[publicationKey]catalogPortClaim
}

func (p *catalogAppPublications) setPeerPort(key publicationKey, claim catalogPortClaim) error {
	var scope appconfig.DiscoveryScope
	if claim.authorized {
		scope = key.scope
	}
	for id, other := range p.claims {
		if id != key && other.authorized && other.port == claim.port && other.udp == claim.udp {
			if other.container != claim.container {
				return meshcatalog.ErrPublicationUnavailable
			}
			scope |= id.scope
		}
	}
	return p.manager.ingress.SetDiscoveryPort(p.app.name, p.app.appID, p.app.ip, claim.port, claim.container, claim.udp, scope)
}

func (p *catalogAppPublications) publish(spec meshcatalog.PublishSpec, container uint16, now time.Time) (meshcatalog.Record, error) {
	service := localmesh.ManifestService{Mesh: "default", AppID: spec.AppID, ServiceID: spec.ServiceID,
		Type: spec.Type, Instance: spec.Instance, Port: container, TXT: spec.TXT}
	if err := service.Validate(); err != nil {
		return meshcatalog.Record{}, fmt.Errorf("%w: %v", meshcatalog.ErrPublicationUnavailable, err)
	}
	p.update(spec, container, now, true, appconfig.DiscoveryHost|appconfig.DiscoveryPeers)
	return meshcatalog.Record{}, nil
}

func (p *catalogAppPublications) refresh(spec meshcatalog.PublishSpec, now time.Time) {
	p.update(spec, spec.HostPort, now, false, appconfig.DiscoveryHost|appconfig.DiscoveryPeers)
}

// A generated record follows app lifetime. Rules for the same service and
// container port may independently enable generation in different scopes.
func (p *catalogAppPublications) generatedRefresh() func(time.Time) {
	type generatedService struct {
		spec   meshcatalog.PublishSpec
		scopes appconfig.DiscoveryScope
	}
	generated := make(map[string]generatedService)
	for _, rule := range p.app.discovery.Publish {
		if !rule.GenerateService {
			continue
		}
		port := fmt.Sprint(rule.ContainerPort)
		id := "generated-" + strings.ReplaceAll(rule.Service, ".", "-") + "-" + port
		generated[id] = generatedService{
			spec: meshcatalog.PublishSpec{AppID: p.app.appID, ServiceID: id,
				Type: rule.Service, Instance: p.app.appID[:min(len(p.app.appID), 63-len(port)-1)] + "-" + port,
				HostPort: rule.ContainerPort, Lease: meshcatalog.MaxLease},
			scopes: generated[id].scopes | rule.Scope(),
		}
	}
	if len(generated) == 0 {
		return nil
	}
	order := slices.Sorted(maps.Keys(generated))
	return func(now time.Time) {
		for _, id := range order {
			service := generated[id]
			p.update(service.spec, service.spec.HostPort, now, false, service.scopes)
		}
	}
}

func (p *catalogAppPublications) update(spec meshcatalog.PublishSpec, container uint16, now time.Time, changed bool, scopes appconfig.DiscoveryScope) {
	p.manager.mu.Lock()
	defer p.manager.mu.Unlock()
	if p.manager.runtimeLocked() != p.enrollment || p.enrollment.ctx.Err() != nil {
		return
	}
	active := p.manager.meshLocked(p.enrollment)
	for _, scope := range []appconfig.DiscoveryScope{appconfig.DiscoveryHost, appconfig.DiscoveryWendyNet, appconfig.DiscoveryCloud} {
		if scopes&scope == 0 {
			continue
		}
		port, bind, allowed := p.app.discovery.Publication(spec.Type, container, scope)
		key := publicationKey{spec.ServiceID, scope}
		old, exists := p.claims[key]
		if !allowed || scope != appconfig.DiscoveryHost && !p.enrollment.device.IsValid() {
			if exists {
				p.releaseLocked(key, old, now)
			}
			continue
		}
		udp := strings.HasSuffix(spec.Type, "._udp")
		claim := catalogPortClaim{port: port, container: container, udp: udp, bind: bind}
		record := spec
		record.HostPort = port
		if exists && (old.port != port || old.container != container || old.bind != bind || old.udp != udp) {
			if err := p.releaseLocked(key, old, now); err != nil {
				continue
			}
			old, exists = catalogPortClaim{}, false
		}
		if scope == appconfig.DiscoveryHost {
			claim.closeHost = old.closeHost
			claim.hostBind = old.hostBind
			if claim.closeHost == nil {
				protocol := "tcp"
				if udp {
					protocol = "udp"
				}
				close, actualBind, err := p.app.hostPorts.acquire(protocol, bind, port, p.app.ip, container)
				if err != nil {
					p.manager.logger.Debug("host service endpoint unavailable", zap.Error(err))
					continue
				}
				claim.closeHost = close
				claim.hostBind = actualBind
			}
			p.manager.host.Publish(p.app.name+"/"+key.id, meshcatalog.LANPublication{Service: record, Bind: claim.hostBind, Expires: now.Add(spec.Lease)})
		} else {
			want := scope == appconfig.DiscoveryCloud || active != nil
			claim.authorized = want
			if !changed && exists && old.authorized == want &&
				(scope == appconfig.DiscoveryCloud || old.mesh == active) {
				continue
			}
			if err := p.setPeerPort(key, claim); err != nil {
				p.manager.logger.Debug("service endpoint unavailable", zap.Error(err))
				continue
			}
			switch scope {
			case appconfig.DiscoveryCloud:
				p.manager.cloud.Publish(p.app.name, record)
			case appconfig.DiscoveryWendyNet:
				if active != nil {
					if _, err := active.catalog.Publish(record, now); err == nil {
						claim.mesh = active
					} else {
						p.manager.logger.Debug("could not publish Wendy Net service", zap.Error(err))
						if !exists || old.mesh != active {
							claim.authorized = false
							_ = p.setPeerPort(key, claim)
						} else {
							claim = old
						}
					}
				}
			}
		}
		p.claims[key] = claim
	}
}

func (p *catalogAppPublications) withdraw(serviceID string, now time.Time) (meshcatalog.Record, error) {
	p.manager.mu.Lock()
	defer p.manager.mu.Unlock()
	var result error
	for key, claim := range p.claims {
		if key.id != serviceID {
			continue
		}
		result = errors.Join(result, p.releaseLocked(key, claim, now))
	}
	return meshcatalog.Record{}, result
}

func (p *catalogAppPublications) releaseLocked(key publicationKey, claim catalogPortClaim, now time.Time) error {
	if key.scope != appconfig.DiscoveryHost {
		claim.authorized = false
		_ = p.setPeerPort(key, claim)
	}
	switch key.scope {
	case appconfig.DiscoveryHost:
		p.manager.host.Publish(p.app.name+"/"+key.id, meshcatalog.LANPublication{})
		claim.closeHost()
	case appconfig.DiscoveryCloud:
		p.manager.cloud.Withdraw(p.app.name, key.id)
	case appconfig.DiscoveryWendyNet:
		if active := p.manager.meshLocked(p.enrollment); active != nil && claim.mesh == active {
			if _, err := active.catalog.Remove(p.app.appID, key.id, now); err != nil {
				p.claims[key] = claim
				return err
			}
		}
	}
	delete(p.claims, key)
	return nil
}

func (p *catalogAppPublications) close() {
	for key := range p.claims {
		_, _ = p.withdraw(key.id, time.Now())
	}
}
