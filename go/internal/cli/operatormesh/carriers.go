package operatormesh

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/wendylabsinc/WendyOS/go/babel"
	"github.com/wendylabsinc/wendy/go/internal/agent/localmesh"
	"github.com/wendylabsinc/wendy/go/internal/cli/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/cli/netmesh/carriers"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicepin"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteusb"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshoperatorlink"
	"github.com/wendylabsinc/wendy/go/internal/shared/terminaloutput"
)

type managedCarrier struct {
	peer meshid.Device
	cost uint16
}

type sourceState struct {
	starting  bool
	available func() bool
	reason    string
}

func (s *Session) startSource(name string) {
	s.carrierMu.Lock()
	defer s.carrierMu.Unlock()
	if s.sources == nil {
		s.sources = make(map[string]sourceState)
	}
	// Retry loops after a failed first check aren't initial startup.
	if _, known := s.sources[name]; !known {
		s.sources[name] = sourceState{starting: true}
	}
}

func (s *Session) setSourceReady(name string, available func() bool, err error) {
	s.carrierMu.Lock()
	defer s.carrierMu.Unlock()
	if s.sources == nil {
		s.sources = make(map[string]sourceState)
	}
	s.sources[name] = sourceState{available: available, reason: carriers.UnavailableReason(name, err)}
}

func (s *Session) ReadyCarriers() []string {
	return s.CarrierStatus().OperatorCarriers
}

// CarrierStatus snapshots the live checks together. A forwarding link takes
// precedence over its discovery source (e.g. BLE may stop advertising).
func (s *Session) CarrierStatus() grpcclient.OperatorCarrierStatus {
	s.runMu.Lock()
	scanned, partialAt := s.initialScanDone, s.partialReadyAt
	s.runMu.Unlock()
	complete := false
	select {
	case <-scanned:
		complete = true
	default:
	}
	s.carrierMu.Lock()
	sources := maps.Clone(s.sources)
	s.carrierMu.Unlock()
	snapshot := s.Snapshot()
	peers := make(map[meshid.Device]struct{})
	ready := make(map[string]bool)
	for _, link := range snapshot.Links {
		if link.Retiring {
			continue
		}
		peers[link.Device] = struct{}{}
		if link.ForwardingReady && link.Transport != "" {
			ready[link.Transport] = true
		}
	}
	status := grpcclient.OperatorCarrierStatus{AuthenticatedPeers: len(peers)}
	for name, source := range sources {
		switch {
		case ready[name]:
			continue
		case source.starting:
			status.PendingCarriers = append(status.PendingCarriers, name)
		case source.available != nil && source.available():
			ready[name] = true
		default:
			status.UnavailableCarriers = append(status.UnavailableCarriers, name)
			if source.reason != "" {
				if status.CarrierReasons == nil {
					status.CarrierReasons = make(map[string]string)
				}
				status.CarrierReasons[name] = source.reason
			}
		}
	}
	if complete || (len(ready) > 0 && !partialAt.IsZero() && !time.Now().Before(partialAt)) {
		status.OperatorCarriers = slices.Sorted(maps.Keys(ready))
		if status.OperatorCarriers == nil {
			status.OperatorCarriers = []string{}
		}
	}
	slices.Sort(status.PendingCarriers)
	slices.Sort(status.UnavailableCarriers)
	return status
}

func (s *Session) carrierConfig() carriers.Config {
	return carriers.Config{
		InitialScanComplete: func(pendingCandidates bool) {
			s.pendingCandidates = pendingCandidates
			close(s.initialScanDone)
		},
		SourceStarting: s.startSource,
		SourceReady:    s.setSourceReady,
		Credentials:    s.Node.Credentials,
		Snapshot:       s.Snapshot,
		Connect:        s.connectCandidate,
		Sources:        s.options.CarrierSources,
		Limits:         carriers.Limits{AuthenticatedTTL: 15 * time.Minute},
	}
}

func (s *Session) runCarriers(ctx context.Context) error {
	if s.options.CarrierSources != nil {
		return carriers.Run(ctx, s.carrierConfig())
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	usbScan := make(chan bool, 1)
	s.startSource(localmesh.CarrierLiteUSB)
	probes := 0
	options := liteusb.Options{
		ConnectAttempt: s.options.USBConnectAttempt,
		InitialScan: func(found bool) {
			if !found {
				s.setSourceReady(localmesh.CarrierLiteUSB, nil, nil)
			}
			usbScan <- found
		},
		ProbeActive: func(active bool) {
			s.carrierMu.Lock()
			defer s.carrierMu.Unlock()
			if active {
				probes++
			} else {
				probes--
			}
			s.sources[localmesh.CarrierLiteUSB] = sourceState{starting: probes > 0, reason: carriers.UnavailableReason(localmesh.CarrierLiteUSB, nil)}
		},
	}
	go func() {
		defer close(done)
		liteusb.Run(ctx, s.Node.Credentials.Device, s.connectUSB, options, func(err error) {
			if s.options.ReportCarrierFailure != nil {
				s.options.ReportCarrierFailure(localmesh.CarrierLiteUSB, err)
			}
		})
	}()
	defer func() { cancel(); <-done }()
	cfg := s.carrierConfig()
	complete := cfg.InitialScanComplete
	cfg.InitialScanComplete = func(pending bool) {
		select {
		case usb := <-usbScan:
			complete(usb || pending)
		case <-ctx.Done():
		}
	}
	return carriers.Run(ctx, cfg)
}

func (s *Session) connectUSB(ctx context.Context, port string, peer meshid.Device, stream net.Conn) error {
	candidate := carriers.Candidate{Address: port, Device: peer, Transport: localmesh.CarrierLiteUSB, Cost: localmesh.EthernetLinkCost}
	return s.connectRouter(ctx, candidate, func(config *tls.Config) (*tls.Conn, error) {
		setup, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		secure := tls.Client(stream, config)
		return secure, secure.HandshakeContext(setup)
	})
}

func (s *Session) connectCandidate(ctx context.Context, candidate carriers.Candidate) error {
	err := s.connectRouter(ctx, candidate, func(config *tls.Config) (*tls.Conn, error) {
		return dialOperatorTLS(ctx, candidate, config)
	})
	if err != nil && ctx.Err() == nil && !errors.Is(err, carriers.ErrUnsupportedPeer) && s.options.ReportCarrierFailure != nil {
		s.options.ReportCarrierFailure(candidate.Transport, err)
	}
	return err
}

func (s *Session) connectRouter(ctx context.Context, candidate carriers.Candidate, dial func(*tls.Config) (*tls.Conn, error)) (result error) {
	if os.Getenv("WENDY_MESH_DEBUG") == "1" {
		defer func() {
			fmt.Fprintf(terminaloutput.Stderr, "wendy: mesh %s candidate %s hint=%x capabilities=%02x finished: %v\n", candidate.Transport, candidate.Address, candidate.Hint, candidate.Capabilities, result)
		}()
	}
	var peer meshid.Device
	config := &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, NextProtos: []string{meshoperatorlink.RouterALPN}, Certificates: []tls.Certificate{s.Node.Credentials.Certificate}, InsecureSkipVerify: true, SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("the discovered router did not provide a TLS certificate")
			}
			actual, err := meshid.DeviceFromCert(state.PeerCertificates[0])
			if err != nil {
				return err
			}
			if actual.Tenant() != s.Node.Credentials.Device.Tenant() {
				return errors.New("the discovered router belongs to a different organization")
			}
			if candidate.Device.IsValid() && actual != candidate.Device {
				return errors.New("the router certificate does not match its advertised device identity")
			}
			id := actual.UUID()
			if candidate.Transport == carriers.BLE && candidate.Hint != ([4]byte{}) && candidate.Hint != ([4]byte(id[:4])) {
				return errors.New("the Bluetooth router certificate does not match its advertised device identity")
			}
			cfg := s.routerConfig
			cfg.Router = actual
			pinned, err := meshoperatorlink.ClientTLSConfig(cfg, s.Node.Credentials.Certificate)
			if err != nil {
				return err
			}
			if err = pinned.VerifyConnection(state); err != nil {
				return err
			}
			pins, err := devicepin.Open(s.options.StateDirectory)
			if err != nil {
				return err
			}
			if err = pins.CheckAndUpdate(state.PeerCertificates[0], actual.Principal()); err != nil {
				return err
			}
			peer = actual
			return nil
		}}
	// Use the base router ALPN so older routers still receive the full operator
	// chain for role binding. A classical Lite router sends only its leaf, so
	// both client verification steps use the provisioned issuer candidates.
	config.NextProtos = []string{meshoperatorlink.RouterALPN}
	secure, err := dial(config)
	if err != nil {
		// BLE's existing advertisement has no platform/role bit. A first
		// ordinary ALPN mismatch is remembered for this exact radio hint;
		// do not repeatedly spend TLS flights on a Lite-only carrier.
		if strings.Contains(err.Error(), "no application protocol") {
			return fmt.Errorf("%w: %s", carriers.ErrUnsupportedPeer, candidate.Address)
		}
		return err
	}
	cfg := s.routerConfig
	cfg.Router = peer
	link, err := meshoperatorlink.RouterClient(meshoperatorlink.WithManifestHaveBatches(ctx), secure, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = link.Close(); link.Wait() }()
	peer = link.Peer()
	if os.Getenv("WENDY_MESH_DEBUG") == "1" {
		fmt.Fprintf(terminaloutput.Stderr, "wendy: mesh %s authenticated %s\n", candidate.Transport, peer.Principal())
	}
	candidate.Authenticated(peer)
	s.linkMu.Lock()
	s.links[link] = managedCarrier{peer: peer, cost: candidate.Cost}
	s.choosePreferredLocked()
	s.linkMu.Unlock()
	defer func() {
		s.linkMu.Lock()
		delete(s.links, link)
		s.choosePreferredLocked()
		// A management stream belongs to this peer's physical carriers. An
		// indefinite router can encounter many peers over its lifetime; retain
		// no gRPC reconnect loop after the last usable carrier disappears.
		var retired *grpcclient.AgentConnection
		if !s.hasDirectPeerLocked(peer) {
			s.agentMu.Lock()
			retired = s.agentClients[peer]
			delete(s.agentClients, peer)
			s.agentMu.Unlock()
		}
		s.linkMu.Unlock()
		if retired != nil {
			_ = retired.Close()
		}
	}()
	ctx = localmesh.WithLinkAttachmentReceiver(ctx, func(id babel.LinkID) {
		candidate.AttachedLink(id)
		if candidate.Transport == localmesh.CarrierLiteUSB {
			liteusb.MarkAdmitted(ctx)
		}
	})
	return s.Node.AttachOperatorRouterLink(localmesh.WithCarrier(ctx, candidate.Transport), link, candidate.Cost)
}

func (s *Session) choosePreferredLocked() {
	defer func() {
		if s.linkChanged != nil {
			select {
			case s.linkChanged <- struct{}{}:
			default:
			}
		}
	}()
	var best *meshoperatorlink.RouterLink
	var metadata managedCarrier
	for link, value := range s.links {
		if !link.Live() {
			continue
		}
		if best == nil || value.cost < metadata.cost || (value.cost == metadata.cost && meshid.Compare(value.peer, metadata.peer) < 0) {
			best, metadata = link, value
		}
	}
	if best == nil {
		s.link = nil
		return
	}
	s.link = best.Link
	s.adjacentPeer = metadata.peer
}

func (s *Session) hasDirectPeer(peer meshid.Device) bool {
	s.linkMu.RLock()
	defer s.linkMu.RUnlock()
	return s.hasDirectPeerLocked(peer)
}

func (s *Session) hasDirectPeerLocked(peer meshid.Device) bool {
	for link, value := range s.links {
		if value.peer == peer && link.Live() {
			return true
		}
	}
	return false
}

func (s *Session) openAgentForPeer(ctx context.Context, peer meshid.Device) (net.Conn, error) {
	s.linkMu.RLock()
	var best *meshoperatorlink.RouterLink
	cost := ^uint16(0)
	for link, value := range s.links {
		if value.peer == peer && link.Live() && value.cost < cost {
			best, cost = link, value.cost
		}
	}
	s.linkMu.RUnlock()
	if best == nil {
		return nil, io.ErrClosedPipe
	}
	return best.OpenAgent(ctx)
}
