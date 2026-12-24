// Package liteconnect connects selected Wendy Lite boards over USB, BLE, LAN, mesh or Cloud.
package liteconnect

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/discovery"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	"github.com/wendylabsinc/wendy/go/internal/shared/serialsession"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AppRequirementsUnsupportedError reports that the device firmware does not
// support what the app being deployed requires. Missing names the unsupported
// capability (e.g. "native apps", "WASM apps").
type AppRequirementsUnsupportedError struct {
	Device  models.ExternalDevice
	Missing string
	// Target is the chip of the device ("esp32c61"), when its firmware
	// reports it; empty for a device without Wendy Lite firmware.
	Target string
}

func (e *AppRequirementsUnsupportedError) Error() string {
	message := fmt.Sprintf("device %s does not support %s", e.Device.DisplayName, e.Missing)
	if strings.HasPrefix(e.Device.ID, "vm:") {
		profile := "wendy-lite"
		if e.Missing == "native apps" {
			profile = "wendy-lite-native"
		}
		message += fmt.Sprintf("; create a compatible simulator with 'wendy vm create <name> --profile %s', then run with 'wendy run --device vm:<name>'", profile)
	}
	return message
}

// Connector holds per-caller WendyCom policy. Construct it with New. Configure
// overrides before sharing the connector with concurrent operations.
type Connector struct {
	// Retry reports a failed serial connection before a bounded retry.
	Retry func(port string, err error, next, limit int)
	// Board resolves a board that advertised only a hardware ID.
	Board func(context.Context, string) (tenant, device string, err error)
	// Relay opens a signed Cloud session. A rejected Lite leaf can be renewed once.
	Relay func(context.Context, models.ExternalDevice, bool) (*grpc.ClientConn, context.Context, liteclient.RelayOptions, error)
	// Leaf returns the alternate operator leaf for primary-incompatible firmware.
	Leaf     func(context.Context, *config.AuthConfig) (config.CertificateInfo, error)
	identity func(context.Context, *config.AuthConfig) (config.CertificateInfo, string, error)
	deviceCA func(*config.AuthConfig) liteclient.LiteDeviceCAChain
}

// New uses the saved login without prompting or writing to the terminal.
func New() Connector {
	return Connector{
		Board: func(ctx context.Context, id string) (string, string, error) {
			return ResolveBoard(ctx, id, func() (*config.AuthConfig, error) {
				cfg, err := config.Load()
				if err != nil {
					return nil, err
				}
				return config.ResolveAuth(cfg, "", nil)
			})
		},
		Relay:    dialLiteCloudRelay,
		Leaf:     LocalLeaf,
		identity: LocalIdentity,
		deviceCA: liteDeviceCAChain,
	}
}

// ConnectSensorLinkContext opens a cancellable WendyCom connection using the
// saved account policy. The caller owns the returned client.
func ConnectSensorLinkContext(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	return New().ConnectSensorLink(ctx, device)
}

// ConnectSensorLink rejects missing firmware before any transport is opened.
func (c Connector) ConnectSensorLink(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	if device.ConnectionInfo["needsInstall"] == "true" {
		return nil, &AppRequirementsUnsupportedError{Device: device, Missing: "Wendy Lite firmware (none installed)"}
	}
	return c.Connect(ctx, device)
}

// ConnectEnrollment uses the selected physical USB board even if the picker
// also found a mesh route. Never send enrollment credentials over the network.
func (c Connector) ConnectEnrollment(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	if device.ConnectionType() != "USB" {
		return nil, fmt.Errorf("Wendy Lite enrollment requires a USB connection; select the board's USB device")
	}
	return c.connectSelectedUSB(ctx, liteclient.NewWendyLiteClient(), device)
}

// Connect opens a WendyLiteClient connection to the device over serial,
// LAN or BLE (with mTLS when the device advertises it), or through the Wendy
// Cloud relay. The caller must Close the client.
func (c Connector) Connect(ctx context.Context, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client := liteclient.NewWendyLiteClient()
	switch device.ConnectionInfo["type"] {
	case "Mesh":
		if err := c.connectMeshLite(ctx, client, device); err != nil {
			return nil, fmt.Errorf("connect to mesh Wendy Lite: %w", err)
		}
	case "USB":
		if device.MeshSelector != "" {
			routed, err := preferredMeshLite(ctx, device)
			if err != nil {
				return nil, err
			}
			if routed != nil {
				if err := c.connectMeshLite(ctx, client, *routed); err != nil {
					return nil, err
				}
				return client, nil
			}
		}
		return c.connectSelectedUSB(ctx, client, device)
	case "LAN":
		ip := device.ConnectionInfo["ip"]
		port := device.ConnectionInfo["port"]
		if ip == "" || port == "" {
			return nil, fmt.Errorf("wendy-lite provider: missing IP or port in connection info")
		}
		addr := net.JoinHostPort(ip, port)
		if device.ConnectionInfo["mtls"] == "true" {
			legacy, err := legacyLiteIdentity(device)
			if err != nil {
				return nil, err
			}
			if legacy == nil && device.ConnectionInfo["enrolledDeviceId"] == "" {
				return nil, fmt.Errorf("this board does not advertise its enrolled identity (mDNS principal=); update its firmware, or connect over USB or Wendy Cloud")
			}
			if legacy != nil {
				if err := c.connectWithLegacyIdentities(ctx, legacy.orgID, func(cert tls.Certificate, chain string, _ liteclient.LiteDeviceCAChain, _ liteclient.LiteOperatorLeaf) error {
					return client.ConnectWithLegacyAuthenticationContext(ctx, addr, cert, chain, legacy.orgID, legacy.assetID)
				}); err != nil {
					return nil, err
				}
				return client, nil
			}
			if err := c.connectWithIdentities(ctx, device.ConnectionInfo["tenantId"], func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error {
				if tenant := device.ConnectionInfo["tenantId"]; tenant != "" {
					leaf, err := x509.ParseCertificate(cert.Certificate[0])
					if err != nil {
						return err
					}
					identity, ok, err := certs.IdentityFromCert(leaf)
					if err != nil {
						return err
					}
					if !ok || identity.TenantUUID != tenant {
						return fmt.Errorf("client identity does not match advertised PKI tenant; sign in to the board's organization with wendy auth login --email <email>")
					}
				}
				return client.ConnectWithPKIAuthenticationContext(ctx, addr, cert, chain, device.ConnectionInfo["enrolledDeviceId"], lite, fallback)
			}); err != nil {
				return nil, err
			}
		} else {
			if err := client.ConnectInsecureContext(ctx, addr); err != nil {
				return nil, fmt.Errorf("connect to device: %w", err)
			}
		}
	case "BLE":
		address := device.ConnectionInfo["address"]
		if address == "" {
			return nil, fmt.Errorf("wendy-lite provider: missing BLE address in connection info")
		}
		// A missing or unparsable PSM is not an error: ConnectViaBLE reads the
		// device's info service itself and falls back to the well-known PSM.
		psm64, _ := strconv.ParseUint(device.ConnectionInfo["psm"], 10, 16)
		psm := uint16(psm64)
		if device.ConnectionInfo["mtls"] == "true" {
			// Firmware without the principal characteristic advertises only its
			// hardware id, so Cloud maps it to the enrolled device UUID. Either way
			// the pin is checked against the board's TLS leaf.
			tenant, deviceID := device.ConnectionInfo["tenantId"], device.ConnectionInfo["enrolledDeviceId"]
			if deviceID == "" {
				if c.Board == nil {
					return nil, fmt.Errorf("wendy-lite provider: Wendy Cloud board lookup is not available")
				}
				var err error
				if tenant, deviceID, err = c.Board(ctx, device.ConnectionInfo["deviceId"]); err != nil {
					return nil, err
				}
			}
			if err := c.connectWithIdentities(ctx, tenant, func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error {
				return client.ConnectViaBLEWithPKIAuthenticationContext(ctx, address, psm, cert, chain, deviceID, lite, fallback)
			}); err != nil {
				return nil, err
			}
		} else {
			if err := client.ConnectViaBLEContext(ctx, address, psm, nil); err != nil {
				return nil, fmt.Errorf("connect to device over BLE: %w", err)
			}
		}
	case "Cloud":
		assetID := device.ConnectionInfo["assetId"]
		if assetID == "" {
			return nil, fmt.Errorf("wendy-lite provider: missing Cloud asset ID in connection info")
		}
		if c.Relay == nil {
			return nil, fmt.Errorf("wendy-lite provider: Wendy Cloud connections are not available")
		}
		connect := func(renew bool) (err error) {
			cc, ctx, options, err := c.Relay(ctx, device, renew)
			if err != nil {
				return err
			}
			defer func() {
				if err != nil {
					cc.Close()
				}
			}()
			if device.ConnectionInfo["tenantId"] == "" || device.ConnectionInfo["deviceId"] == "" {
				return fmt.Errorf("wendy-lite provider: missing Cloud tenant or device identity")
			}
			// The one-shot relay grant binds both the operator principal and
			// its key. Use the signer's identity, never another stored login.
			selected := options.OperatorIdentity
			if selected.PrincipalURI == "" {
				return fmt.Errorf("missing selected Cloud operator identity")
			}
			key, err := selected.PrivateKeyPEM()
			if err != nil {
				return err
			}
			cert, err := certs.TLSKeyPair(selected.PemCertificate, selected.PemCertificateChain, key)
			if err != nil {
				return err
			}
			leaf, err := x509.ParseCertificate(cert.Certificate[0])
			if err != nil {
				return err
			}
			identity, ok, err := certs.IdentityFromCert(leaf)
			if err != nil {
				return err
			}
			if !ok || identity.TenantUUID != device.ConnectionInfo["tenantId"] {
				return fmt.Errorf("operator identity does not match selected device tenant")
			}
			if identity.Principal != selected.PrincipalURI {
				return fmt.Errorf("operator certificate does not match selected Cloud principal")
			}
			return client.ConnectViaRelay(ctx, cc, assetID, cert, options.DeviceTrustChainPEM, device.ConnectionInfo["deviceId"], options)
		}
		err := connect(false)
		// Cloud refuses a Lite leaf it no longer accepts (revoked, or not
		// pki-core's Lite profile) before attestation: request a fresh one once.
		if s := status.Convert(err); s.Code() == codes.PermissionDenied && s.Message() == "invalid Lite principal request" {
			err = connect(true)
		}
		if err != nil {
			return nil, fmt.Errorf("connect to device via Wendy Cloud: %w", err)
		}

	default:
		return nil, fmt.Errorf("wendy-lite provider: unsupported connection type: %s", device.ConnectionInfo["type"])
	}
	return client, nil
}

type liteLegacyIdentity struct {
	orgID   int32
	assetID int32
}

// Legacy IDs select a trust path; TLS must still authenticate the exact asset.
// An advertised tenant always selects PKI, even if legacy hints are also present.
func legacyLiteIdentity(device models.ExternalDevice) (*liteLegacyIdentity, error) {
	info := device.ConnectionInfo
	if info["tenantId"] != "" || (info["orgId"] == "" && info["assetId"] == "") {
		return nil, nil
	}
	org, orgErr := strconv.ParseInt(info["orgId"], 10, 32)
	asset, assetErr := strconv.ParseInt(info["assetId"], 10, 32)
	if orgErr != nil || assetErr != nil || org <= 0 || asset <= 0 {
		return nil, fmt.Errorf("legacy Wendy Lite device must advertise a valid organization and asset ID")
	}
	return &liteLegacyIdentity{orgID: int32(org), assetID: int32(asset)}, nil
}

// liteLeafCertificate loads the session's Lite operator leaf through
// c.Leaf. A zero certificate and nil error mean the session has none.
func (c Connector) liteLeafCertificate(ctx context.Context, auth *config.AuthConfig) (tls.Certificate, error) {
	info, err := c.Leaf(ctx, auth)
	if err != nil || info.PemCertificate == "" {
		return tls.Certificate{}, err
	}
	keyPEM, err := info.PrivateKeyPEM()
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("loading Lite operator key: %w", err)
	}
	cert, err := certs.TLSKeyPair(info.PemCertificate, info.PemCertificateChain, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("parsing Lite operator certificate: %w", err)
	}
	return cert, nil
}

// connectWithIdentities tries eligible operator sessions until one connects.
// The resolver retains the tenant credential and handles certificate renewal;
// tenant sessions also get the Lite Device CA chain loader the relay uses.
func (c Connector) connectWithIdentities(ctx context.Context, advertisedTenant string, connect func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error) error {
	return c.connectWithScopedIdentities(ctx, advertisedTenant, 0, connect)
}

func (c Connector) connectWithLegacyIdentities(ctx context.Context, orgID int32, connect func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error) error {
	if orgID <= 0 {
		return fmt.Errorf("legacy Wendy Lite connection requires an organization ID")
	}
	return c.connectWithScopedIdentities(ctx, "", orgID, connect)
}

func (c Connector) connectWithScopedIdentities(ctx context.Context, advertisedTenant string, legacyOrg int32, connect func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error) error {
	return c.connectWithScopedPrincipal(ctx, advertisedTenant, legacyOrg, "", connect)
}

// A mesh dial uses the selected primary context, rather than trying unrelated
// saved logins in the same tenant as physical discovery historically permits.
func (c Connector) connectWithScopedPrincipal(ctx context.Context, advertisedTenant string, legacyOrg int32, primary string, connect func(cert tls.Certificate, chain string, lite liteclient.LiteDeviceCAChain, fallback liteclient.LiteOperatorLeaf) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.identity == nil {
		return fmt.Errorf("wendy-lite provider: Lite operator identity resolver is not available")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("wendy-lite provider: loading operator sessions: %w", err)
	}
	if primary != "" {
		auth, err := config.ResolveAuth(cfg, "", nil)
		if err != nil {
			return err
		}
		cfg.Auth = []config.AuthConfig{*auth}
	}
	var connectErrs []error
	for i := range cfg.Auth {
		if err := ctx.Err(); err != nil {
			return err
		}
		auth := &cfg.Auth[i]
		if len(auth.Certificates) == 0 {
			continue
		}
		leaves, err := certs.ParseCertsFromPEM([]byte(auth.Certificates[0].PemCertificate))
		if err != nil || len(leaves) != 1 {
			continue
		}
		identity, hasIdentity, err := certs.IdentityFromCert(leaves[0])
		if err != nil || !hasIdentity {
			continue
		}
		if legacyOrg > 0 {
			if identity.TenantUUID != "" || identity.OrgID != legacyOrg || identity.EntityType != certs.EntityUser {
				continue
			}
		} else if identity.TenantUUID == "" || !strings.HasPrefix(identity.Principal, "spiffe://wendy.sh/tenant/"+identity.TenantUUID+"/operator/") {
			continue
		}
		if primary != "" && identity.Principal != primary {
			continue
		}
		// Discovery is only a selection hint. The TLS verifier still checks the
		// device's authenticated tenant and identity after this filtering.
		if advertisedTenant != "" && identity.TenantUUID != advertisedTenant {
			continue
		}
		name := auth.Name
		if name == "" {
			name = auth.CloudGRPC
		}
		certInfo, deviceTrust, err := c.identity(ctx, auth)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			connectErrs = append(connectErrs, fmt.Errorf("context %q: %w", name, err))
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		keyPEM, err := certInfo.PrivateKeyPEM()
		if err != nil {
			connectErrs = append(connectErrs, fmt.Errorf("context %q: loading Lite client key: %w", name, err))
			continue
		}
		cert, err := certs.TLSKeyPair(certInfo.PemCertificate, certInfo.PemCertificateChain, keyPEM)
		if err != nil {
			connectErrs = append(connectErrs, fmt.Errorf("context %q: parsing Lite mTLS certificate: %w", name, err))
			continue
		}
		var lite liteclient.LiteDeviceCAChain
		if legacyOrg == 0 && c.deviceCA != nil {
			lite = c.deviceCA(auth)
		}
		var fallback liteclient.LiteOperatorLeaf
		if legacyOrg == 0 && c.Leaf != nil {
			fallback = func(handshake context.Context) (tls.Certificate, error) {
				return c.liteLeafCertificate(handshake, auth)
			}
		}
		if err := connect(cert, deviceTrust, lite, fallback); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			connectErrs = append(connectErrs, fmt.Errorf("context %q: %w", name, err))
			continue
		}
		return nil
	}

	if len(connectErrs) == 0 {
		if legacyOrg > 0 {
			return fmt.Errorf("no legacy Cloud user login matches organization %s; run 'wendy auth login' for that organization", config.OrganizationLabel("", strconv.FormatInt(int64(legacyOrg), 10)))
		}
		if advertisedTenant != "" {
			return fmt.Errorf("no operator login matches the device's advertised tenant; sign in to its organization with 'wendy auth login --email <email>'")
		}
		return fmt.Errorf("Wendy Lite requires a tenant-scoped operator login; run 'wendy auth login'")
	}
	// Preserve the individual causes so a host can distinguish a locked
	// credential store from a failed network handshake.
	return fmt.Errorf("Wendy Lite connection error: %w", errors.Join(connectErrs...))
}

// serialConnectMaxAttempts bounds how many times connectSerialWithRetry
// retries a USB serial handshake before giving up. A discovery pass already
// confirmed the port completes the Wendy Lite identity handshake, but a
// single handshake round trip can still drop — the same USB-CDC flakiness
// documented in serial_discovery.go's probeWatchdog (WDY-2319) — so retrying
// a few times absorbs that instead of failing the whole build/run outright.
const serialConnectMaxAttempts = 3

// serialConnectRetryDelay is the base backoff between attempts, scaled
// linearly by attempt number. A var so tests can shrink it.
var serialConnectRetryDelay = 400 * time.Millisecond

// connectSerialFn performs a single ConnectToSerial attempt. Indirected so
// tests can simulate transient and permanent failures without real hardware.
var connectSerialFn = func(ctx context.Context, client *liteclient.WendyLiteClient, port string) error {
	return client.ConnectToSerialContext(ctx, port)
}

func (c Connector) connectSelectedUSB(ctx context.Context, client *liteclient.WendyLiteClient, device models.ExternalDevice) (*liteclient.WendyLiteClient, error) {
	port := device.ConnectionInfo["serialPort"]
	if port == "" {
		return nil, fmt.Errorf("wendy-lite provider: missing serial port in connection info")
	}
	if err := c.connectSerialWithRetry(ctx, client, port); err != nil {
		return nil, fmt.Errorf("connect to device via serial: %w", err)
	}
	if device.MeshSelector != "" {
		stop := context.AfterFunc(ctx, func() { client.Close() })
		err := discovery.VerifySelectedSerialIdentity(client, device.ConnectionInfo["deviceId"], device.ConnectionInfo["enrolledDeviceId"], device.ConnectionInfo["tenantId"])
		if !stop() || err != nil {
			client.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	}
	return client, nil
}

// connectSerialWithRetry opens a Wendy Lite serial connection, retrying on
// failure up to serialConnectMaxAttempts times. ConnectToSerial already
// leaves the client in a clean state after a failed attempt (port closed,
// lock released, link cleared), so it's safe to call again on the same
// client. A busy board and a replaced board are not retried: the latter
// closes the client. The caller can report retries.
func (c Connector) connectSerialWithRetry(ctx context.Context, client *liteclient.WendyLiteClient, serialPort string) error {
	var lastErr error
	for attempt := 1; attempt <= serialConnectMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if lastErr = connectSerialFn(ctx, client, serialPort); lastErr == nil || errors.Is(lastErr, serialsession.ErrBusy) || errors.Is(lastErr, liteclient.ErrSelectedBoardChanged) {
			return lastErr
		}
		if attempt < serialConnectMaxAttempts {
			if c.Retry != nil {
				c.Retry(serialPort, lastErr, attempt+1, serialConnectMaxAttempts)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(serialConnectRetryDelay * time.Duration(attempt)):
			}
		}
	}
	return fmt.Errorf(
		"%w after %d attempts — if this keeps happening, make sure no other process (e.g. `idf.py monitor`, `wendy device camera view`) is using %s, or try unplugging and reconnecting the board",
		lastErr, serialConnectMaxAttempts, serialPort,
	)
}
