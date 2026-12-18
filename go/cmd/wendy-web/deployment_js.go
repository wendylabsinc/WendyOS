//go:build js && wasm

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/cli/clouddefaults"
	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/cli/registryclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	_ "golang.org/x/crypto/x509roots/fallback" // Go's inner TLS connection cannot read the browser's trust store.
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/protobuf/proto"
)

// The outer WebSocket is only a byte stream. Its fixed peer carries the
// registry's own gRPC over TLS, with the operator certificate in the handshake.
func registryEndpoints(api string) (string, string, error) {
	if _, _, err := registrycrypto.CustodianKey(api); err != nil {
		return "", "", err
	}
	endpoint, err := cloudrelay.RegistryEndpoint(api, "")
	if err != nil {
		return "", "", err
	}
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		return "", "", err
	}
	return endpoint, "wss://" + net.JoinHostPort(host, "8445") + "/", nil
}

func dialBrowserRegistry(auth *config.AuthConfig) (*grpc.ClientConn, error) {
	endpoint, relay, err := registryEndpoints(auth.CloudGRPC)
	if err != nil {
		return nil, err
	}
	cert := auth.Certificates[0]
	cfg, err := certs.LoadTLSConfig(cert.PemCertificate, cert.PemCertificateChain, cert.PemPrivateKey, "")
	if err != nil {
		return nil, err
	}
	cfg.MinVersion = tls.VersionTLS13
	opts := append(cloudrequest.CorrelationIDDialOptions(),
		grpc.WithTransportCredentials(credentials.NewTLS(cfg)),
		clouddefaults.TunnelDialer(func(ctx context.Context) (net.Conn, error) {
			return dialBrowserTransport(ctx, relay)
		}),
	)
	return grpc.NewClient("passthrough:///"+endpoint, opts...)
}

type deploymentRequest struct {
	org
	KeyID          string   `json:"keyId"`
	ReleaseID      string   `json:"releaseId"`
	ManifestDigest string   `json:"manifestDigest"`
	Devices        []string `json:"devices"`
	Config         string   `json:"configJson"`
	Handle         string   `json:"handle"`
	DeploymentID   string   `json:"deploymentId"`
	Resume         bool     `json:"resume"`
}

type browserDeployment struct {
	slot          org
	handle, keyID string
	prepared      *registryclient.PreparedDeployment
	conn          *grpc.ClientConn
	expires       time.Time
	timer         *time.Timer
}

func (d *browserDeployment) close() {
	d.prepared.Clear()
	_ = d.conn.Close()
}

// A worker retains at most one preparation. The random handle is consumed
// once, expires even in a suspended tab, and cannot select different devices.
func (b *bridge) takeDeployment(handle string) *browserDeployment {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.deployment
	if d == nil || handle != "" && d.handle != handle {
		return nil
	}
	b.deployment = nil
	d.timer.Stop()
	return d
}

func (b *bridge) discardDeployment(handle string) {
	if d := b.takeDeployment(handle); d != nil {
		d.close()
	}
}

func (b *bridge) deploy(r request) (any, error) {
	if b.auth.Settings == nil {
		return nil, errors.New("The console must initialize the registry first")
	}
	api := b.auth.Settings.CloudGRPC
	if r.Method == "registry-deployment-supported" {
		_, _, err := registryEndpoints(api)
		return err == nil, nil
	}
	var p deploymentRequest
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, err
	}
	if r.Method == "registry-deployment-discard" && p.Handle != "" {
		b.discardDeployment(p.Handle)
		return true, nil
	}
	if !registryclient.CanonicalID(p.Tenant) || p.Subject == "" || p.KeyID == "" {
		return nil, errors.New("Missing deployment identity")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	saved, operator, err := b.operator(ctx, p.org, false)
	if err != nil || saved.Profile.Subject != p.Subject || saved.Profile.Tenant != p.Tenant ||
		saved.Certificate.PrincipalURI != saved.Profile.Principal {
		return nil, errors.New("Sign in to this organization again")
	}
	priv, err := browserRegistryKey(saved.Profile, false, false)
	if err != nil || registrycrypto.KeyID(priv.PublicKey().Bytes()) != p.KeyID {
		return nil, errors.New("The browser key changed. Review the deployment again")
	}
	switch r.Method {
	case "registry-deployment-prepare":
		b.discardDeployment("")
		if appconfig.CheckDeploymentConfig(p.Config) != nil {
			return map[string]string{"status": "invalidConfig"}, nil
		}
		var directory cloudpb.GetRecipientKeysResponse
		if err := proto.Unmarshal(r.bytes, &directory); err != nil {
			return nil, errors.New("Invalid key directory response")
		}
		der, err := x509.MarshalPKCS8PrivateKey(operator)
		if err != nil {
			return nil, err
		}
		defer clear(der)
		cert := saved.Certificate
		cert.PemPrivateKey = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
		auth := &config.AuthConfig{CloudGRPC: api, Certificates: []config.CertificateInfo{cert}}
		conn, err := dialBrowserRegistry(auth)
		if err != nil {
			return nil, err
		}
		client, err := registryclient.New(auth, priv, conn)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		prepared, err := client.PrepareDeployment(ctx, p.ReleaseID, p.ManifestDigest, p.Devices, directory.GetKeys())
		if err != nil {
			_ = conn.Close()
			switch {
			case errors.Is(err, registryclient.ErrNoReleaseKey):
				return map[string]string{"status": "approvalRequired"}, nil
			case errors.Is(err, registryclient.ErrDeviceKey):
				return map[string]string{"status": "invalidDeviceKey"}, nil
			default:
				return nil, errors.New("Could not verify or open the release in the registry")
			}
		}
		const lifetime = 2 * time.Minute
		handle := uuid.NewString()
		b.mu.Lock()
		b.deployment = &browserDeployment{slot: p.org, keyID: p.KeyID, handle: handle, prepared: prepared, conn: conn,
			expires: time.Now().Add(lifetime), timer: time.AfterFunc(lifetime, func() { b.discardDeployment(handle) })}
		b.mu.Unlock()
		return map[string]string{"status": "ready", "handle": handle}, nil
	case "registry-deployment-wraps":
		if p.Handle == "" {
			return nil, errors.New("Missing deployment handle")
		}
		d := b.takeDeployment(p.Handle)
		if d == nil {
			return nil, errors.New("Review the deployment again")
		}
		defer d.close()
		if d.slot != p.org || d.keyID != p.KeyID || !time.Now().Before(d.expires) {
			return nil, errors.New("The deployment review expired")
		}
		wraps, err := d.prepared.DeviceWraps(ctx, p.DeploymentID, p.Resume)
		if err != nil {
			return nil, errors.New("Could not prepare the deployment keys")
		}
		// Encode only the device ciphertexts, never the release or deployment key.
		payload, err := proto.Marshal(&cloudpb.AddWrapsRequest{Wraps: wraps})
		return map[string]any{"payload": payload}, err
	default:
		return nil, errors.New("Unknown deployment operation")
	}
}
