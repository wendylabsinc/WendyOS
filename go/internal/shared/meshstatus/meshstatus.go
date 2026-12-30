// Package meshstatus projects authenticated broker observations for clients.
package meshstatus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/meshid"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/sessionbroker"
	"github.com/wendylabsinc/wendy/go/mesh"
)

// Devices uses the same fresh, authenticated directory as CLI
// discovery. In particular, Lite management targets must not be filtered out.
func Devices(snapshot sessionbroker.OperatorDirectory) []discovery.Target {
	rows, _ := Collection(snapshot)
	result := make([]discovery.Target, 0, len(rows))
	for _, row := range rows {
		lite := row.Platform == "Lite"
		if lite {
			// Match the provider's signed native WendyCom admission requirements.
			var info *sessionbroker.OperatorTargetInfo
			for i := range snapshot.Devices {
				if snapshot.Devices[i].Selector == row.Selector {
					info = &snapshot.Devices[i]
					break
				}
			}
			if info == nil {
				continue
			}
			if _, err := LiteDevice(*info); err != nil {
				continue
			}
		}
		result = append(result, discovery.Target{ID: row.Principal, Name: row.Name, Selector: row.Selector, Transport: "Mesh", Lite: lite})
	}
	return result
}

// Summary observes the existing broker without starting radios or
// logging in. Failure stays visible rather than looking like an empty mesh.
func Summary(ctx context.Context) (string, string) {
	cfg, err := config.Load()
	if err != nil {
		return "unavailable", err.Error()
	}
	if _, ok := SelectedCertificate(cfg, ""); !ok {
		return "signed-out", "Sign in to join your organization's Wendy Net."
	}
	if active, failure := sessionbroker.EmbeddedStatus(); !active {
		return "paused", "Wendy Net paused in the background."
	} else if failure != nil {
		return "unavailable", failure.Error()
	}
	view, err := sessionbroker.ReadOperatorDirectory(ctx)
	if err != nil {
		return "searching", "Searching for an authenticated Wendy Net peer over LAN or Bluetooth."
	}
	devices := Devices(view)
	if view.State != "ready" {
		return view.State, "Waiting for authenticated mesh routes."
	}
	topology, err := sessionbroker.ReadOperatorTopology(ctx)
	if err != nil || len(topology.GetPeers()) == 0 {
		return "searching", "Searching for an authenticated Wendy Net peer over LAN or Bluetooth."
	}
	return "ready", fmt.Sprintf("Wendy Net connected via %s · %d reachable devices", strings.Join(mesh.Carriers(topology.GetPeers()), " + "), len(devices))
}

func SelectedCertificate(cfg *config.Config, endpoint string) (config.CertificateInfo, bool) {
	auth, err := config.ResolveAuth(cfg, endpoint, nil)
	if err != nil {
		return config.CertificateInfo{}, false
	}
	for _, certificate := range auth.Certificates {
		peer, err := meshid.PeerFromPrincipal(certificate.PrincipalURI)
		if err == nil && peer.IsOperator() && certificate.PemCertificate != "" && certificate.PemPrivateKey != "" && certificate.PemCertificateChain != "" {
			return certificate, true
		}
	}
	return config.CertificateInfo{}, false
}

func Collection(snapshot sessionbroker.OperatorDirectory) ([]models.MeshDevice, *models.MeshDiscoveryState) {
	state := &models.MeshDiscoveryState{SourceResponseBytes: snapshot.SourceResponseBytes, PollIntervalMillis: snapshot.PollIntervalMillis, HeartbeatMillis: snapshot.HeartbeatMillis, State: snapshot.State, Source: snapshot.Source, Captured: snapshot.Captured, Truncated: snapshot.Truncated}
	if snapshot.State != "ready" || snapshot.Captured > time.Now().Add(time.Second).UnixMilli() || time.Now().UnixMilli()-snapshot.Captured > 10000 {
		if snapshot.State == "ready" {
			state.State = "unavailable"
		}
		return nil, state
	}
	names := make(map[string]string, len(snapshot.Devices))
	for _, d := range snapshot.Devices {
		if !clockskew.Passed(time.UnixMilli(d.Expires), time.Now()) {
			names[d.Principal] = discovery.SanitiseDisplayName(d.Name)
		}
	}
	rows := make([]models.MeshDevice, 0, len(snapshot.Devices))
	for _, d := range snapshot.Devices {
		if clockskew.Passed(time.UnixMilli(d.Expires), time.Now()) {
			continue
		}
		rows = append(rows, models.MeshDevice{Selector: d.Selector, Principal: d.Principal, Tenant: d.Tenant, Device: d.Device, Name: d.Name, Platform: d.Platform, Transport: d.Transport, Address: d.Address, Caps: append([]string(nil), d.Caps...), Expires: d.Expires, Revision: d.Revision, Metric: d.Metric, NextHop: d.NextHop, NextHopName: names[d.NextHop]})
	}
	return rows, state
}

func LiteDevice(info sessionbroker.OperatorTargetInfo) (models.ExternalDevice, error) {
	target, matched, err := sessionbroker.ParseMeshSelector(info.Selector)
	if err != nil || !matched || info.Platform != "Lite" || info.Transport != "mtls-v1" ||
		info.Tenant != target.Tenant().String() || info.Device != target.UUID().String() || info.Principal != target.Principal() {
		return models.ExternalDevice{}, fmt.Errorf("mesh target has no signed Lite WendyCom endpoint")
	}
	name := info.Name
	if name == "" {
		name = info.Device
	}
	return models.ExternalDevice{ID: info.Selector, DisplayName: name, ProviderKey: "wendy-lite", IsWendyDevice: true,
		ConnectionInfo: map[string]string{"type": "Mesh", "selector": info.Selector, "deviceId": info.Device,
			"enrolledDeviceId": info.Device, "tenantId": info.Tenant, "mtls": "true", "caps": strings.Join(info.Caps, ",")}}, nil
}
