//go:build js && wasm

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/browserauth"
	"github.com/wendylabsinc/wendy/go/internal/shared/litetopology"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
	"google.golang.org/protobuf/encoding/protojson"
)

// Bridge uses a same-origin relay and an account-specific credential store.
func (b *bridge) handleBridgeRequest(r request) (any, error) {
	switch r.Method {
	case "auth-signout", "auth-restore", "auth-redirect-complete":
		before := b.auth.Profile()
		result, err := b.handleConsoleRequest(r)
		after := b.auth.Profile()
		if before.Subject != after.Subject || before.Tenant != after.Tenant {
			b.mu.Lock()
			b.closeBridgeDevice()
			b.mu.Unlock()
		}
		return result, err
	case "init", "auth-redirect-begin", "auth-redirect-cancel":
		return b.handleConsoleRequest(r)
	case "pre-enroll":
		var p struct{ Tenant, Name string }
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		if b.auth == nil || strings.TrimSpace(p.Name) == "" || len(p.Name) > 63 {
			return nil, errors.New("Choose a device name before enrollment")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		return b.auth.PreEnroll(ctx, p.Tenant, p.Name, b.deviceDial)
	case "mesh-topology":
		var p struct {
			ID     string `json:"id"`
			Tenant string `json:"tenant"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		if p.ID == "cli://local" {
			return browserauth.LocalCLIUnavailable(), nil
		}
		if b.auth == nil || p.Tenant == "" || b.auth.Profile().Tenant != p.Tenant {
			return nil, errors.New("The signed-in Wendy Cloud organization changed; refresh device discovery")
		}
		return b.auth.MeshTopology(context.Background(), p.ID, b.deviceDial, &http.Client{Transport: authProxyTransport{bridgeWorker: true}, Timeout: 12 * time.Second}), nil
	case "paired-graph-connect":
		return b.pairedGraph(r.Params)
	case "cloud-connect":
		return b.connectBridgeDevice(r)
	case "cloud-discover":
		var p struct {
			All bool `json:"all"`
		}
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assets, err := b.auth.DiscoverFiltered(ctx, b.deviceDial, !p.All)
		profile := b.auth.Profile()
		if profile.Subject != "" {
			event("auth-profile", profile)
		}
		if err != nil {
			return nil, err
		}
		result := []json.RawMessage{}
		for _, asset := range assets {
			result = append(result, json.RawMessage(protojson.Format(asset)))
		}
		return result, nil
	case "camera-list", "camera-start", "camera-read", "lite-camera-start", "lite-camera-frame",
		"device-operation", "device-apps", "data-sources", "data-preview", "data-follow", "data-telemetry":
		return b.bridgeDeviceRequest(r)
	default:
		return nil, errors.New("Unsupported BI device query")
	}
}

// The caller holds b.mu while replacing the active device or signing out.
func (b *bridge) closeBridgeDevice() {
	if b.close != nil {
		b.close()
		b.close = nil
	}
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
	if b.lite != nil {
		b.lite.conn.Close()
		b.lite = nil
	}
	b.camera = agentCamera{}
}

func (b *bridge) connectBridgeDevice(r request) (any, error) {
	var p struct {
		ID     string `json:"id"`
		Tenant string `json:"tenant"`
	}
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, err
	}
	if p.Tenant == "" || b.auth.Profile().Tenant != p.Tenant {
		return nil, errors.New("The signed-in Wendy Cloud organization changed; refresh device discovery")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeBridgeDevice()
	life, stop := context.WithCancel(context.Background())
	setup, finish, cancelSetup := litetopology.BeginSetup(life, 90*time.Second)
	conn, lite, err := b.auth.ConnectBIDevice(setup, p.ID, b.deviceDial, &http.Client{Transport: authProxyTransport{bridgeWorker: true}, Timeout: 15 * time.Second})
	if err != nil {
		cancelSetup()
		stop()
		return nil, err
	}
	if err := finish(); err != nil {
		if lite != nil {
			lite.Close()
		} else {
			conn.Close()
		}
		stop()
		cancelSetup()
		return nil, err
	}
	if lite != nil {
		b.lite, b.life, b.close = newLiteDevice(lite), life, func() { stop(); cancelSetup() }
		return "wendy-lite", nil
	}
	ctx, cancel := context.WithTimeout(life, 35*time.Second)
	defer cancel()
	_, err = conn.AgentService.GetAgentVersion(ctx, &agentpb.GetAgentVersionRequest{})
	if err != nil {
		stop()
		conn.Close()
		return nil, fmt.Errorf("Connecting to cloud device: %w", err)
	}
	b.conn, b.life, b.close = conn, life, stop
	return true, nil
}

func (b *bridge) bridgeDeviceRequest(r request) (any, error) {
	b.mu.Lock()
	conn, life, lite := b.conn, b.life, b.lite
	b.mu.Unlock()
	if lite != nil {
		return lite.handle(life, r)
	}
	if conn == nil {
		return nil, errors.New("Connect to a device first")
	}
	if r.Method == "device-operation" {
		var op deviceOperation
		if err := json.Unmarshal(r.Params, &op); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(life, 30*time.Minute)
		defer cancel()
		return runDeviceOperation(ctx, conn, op)
	}
	if strings.HasPrefix(r.Method, "camera-") {
		return b.camera.handle(life, conn, r)
	}
	if r.Method == "device-apps" {
		return deviceApps(life, conn)
	}
	if strings.HasPrefix(r.Method, "data-") {
		return graphRequest(life, conn, r)
	}
	return nil, errors.New("Unsupported BI device query")
}
