package liteconnect

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrelay"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudunenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/liteclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/models"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/proto/gen/wcomrelaypb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// ResolveBoard finds the single enrollment for an advertised hardware ID.
// Like USB unenroll, it finds the board's asset in the current session's
// organization by the hardware id kept as its serial number.
func ResolveBoard(ctx context.Context, hardwareID string, account func() (*config.AuthConfig, error)) (string, string, error) {
	const signIn = "sign in to Wendy Cloud to resolve this board's identity, or connect over LAN or USB"
	if hardwareID == "" {
		return "", "", fmt.Errorf("this board advertises no hardware id over BLE; connect over LAN or USB")
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if account == nil {
		return "", "", fmt.Errorf("no Wendy Cloud operator session; %s", signIn)
	}
	auth, err := account()
	if err != nil {
		return "", "", fmt.Errorf("%w; %s", err, signIn)
	}
	if auth == nil || len(auth.Certificates) == 0 || auth.Certificates[0].TenantUUID() == "" {
		return "", "", fmt.Errorf("no Wendy Cloud operator session; %s", signIn)
	}
	if err := cloudaccess.EnsureFreshCertificate(ctx, auth); err != nil {
		return "", "", fmt.Errorf("%w; %s", err, signIn)
	}
	conn, err := cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return "", "", fmt.Errorf("%w; %s", err, signIn)
	}
	defer conn.Close()
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return "", "", fmt.Errorf("%w; %s", err, signIn)
	}
	tenant := auth.Certificates[0].TenantUUID()
	assets, err := cloudunenroll.Assets(cloudCtx, cloudpbv2.NewAssetServiceClient(conn), tenant)
	if err != nil {
		return "", "", fmt.Errorf("%w; %s", err, signIn)
	}
	var ids []string
	for _, asset := range assets {
		if asset != nil && accountops.IsLite(asset) && asset.GetSerialNumber() == hardwareID {
			ids = append(ids, cloudunenroll.DeviceID(asset))
		}
	}
	const noAdvert = "this board's firmware does not advertise its enrolled device ID over BLE"
	switch len(ids) {
	case 1:
		return tenant, ids[0], nil
	case 0:
		return "", "", fmt.Errorf("%s, and no enrollment in the selected organization carries its hardware id %q; connect over LAN, USB or Wendy Cloud, or enroll the board", noAdvert, hardwareID)
	}
	return "", "", fmt.Errorf("%s, and several enrollments (devices %s) carry its hardware id %q; connect over LAN, USB or Wendy Cloud, or remove the extra ones with 'wendy device unenroll --cloud-only --device <asset-id>'", noAdvert, strings.Join(ids, ", "), hardwareID)
}

// LocalIdentity uses the session's primary credential for LAN, BLE and mesh.
// LocalLeaf supplies the P-256 Lite leaf for boards that cannot verify it.
func LocalIdentity(ctx context.Context, auth *config.AuthConfig) (config.CertificateInfo, string, error) {
	if err := ctx.Err(); err != nil {
		return config.CertificateInfo{}, "", err
	}
	if auth == nil || len(auth.Certificates) == 0 {
		return config.CertificateInfo{}, "", fmt.Errorf("no operator certificate; run 'wendy auth login'")
	}
	if err := cloudaccess.EnsureFreshCertificate(ctx, auth); err != nil {
		return config.CertificateInfo{}, "", fmt.Errorf("%w; run 'wendy auth login' for this context", err)
	}
	cert, err := cloudrelay.LiteOperatorIdentity(auth.Certificates[0])
	if err != nil {
		return config.CertificateInfo{}, "", err
	}
	// An explicit client-identity override must not replace device trust.
	trust := auth.Certificates[0].PemCertificateChain
	if trust == "" {
		return config.CertificateInfo{}, "", fmt.Errorf("auth context has no device CA chain; run 'wendy auth login'")
	}
	return cert, trust, nil
}

// LocalLeaf returns the session's P-256 Lite operator leaf, which LAN, BLE
// and mesh present only to a board that cannot verify the ML-DSA primary. It
// requests one when missing or near expiry, as the Cloud relay does. An explicit
// WENDY_LITE_OPERATOR_* identity already replaces the primary, so it adds none.
func LocalLeaf(ctx context.Context, auth *config.AuthConfig) (config.CertificateInfo, error) {
	if os.Getenv("WENDY_LITE_OPERATOR_CERT") != "" || os.Getenv("WENDY_LITE_OPERATOR_KEY") != "" {
		return config.CertificateInfo{}, nil
	}
	if auth == nil || len(auth.Certificates) == 0 {
		return config.CertificateInfo{}, fmt.Errorf("no operator certificate")
	}
	return OperatorCertificate(ctx, auth, false)
}

// dialLiteCloudRelay opens the broker connection for a selected board. It
// uses the login for the device's cloud and tenant, as a cloud:// selector
// does, and the same connection and call metadata as every other Cloud RPC,
// so the relay sees the user's session (DPoP when the token is key-bound).
func dialLiteCloudRelay(ctx context.Context, device models.ExternalDevice, renew bool) (*grpc.ClientConn, context.Context, liteclient.RelayOptions, error) {
	options := liteclient.RelayOptions{}
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, options, err
	}
	selector := cloudsession.Selector{Endpoint: device.ConnectionInfo["cloud"], TenantUUID: device.ConnectionInfo["tenantId"]}
	if selector.Endpoint == "" || selector.TenantUUID == "" {
		return nil, nil, options, fmt.Errorf("Wendy Lite cloud device has no cloud endpoint or tenant")
	}
	auth, err := selector.Auth(cfg)
	if err != nil {
		return nil, nil, options, err
	}
	options, err = RelayOptions(ctx, auth, renew)
	if err != nil {
		return nil, nil, options, err
	}
	options.Redial = func(ctx context.Context, endpoint string) (*grpc.ClientConn, context.Context, error) {
		// Let gRPC derive TLS's server name from the target. An explicit
		// hostname-only ServerName also replaces :authority, dropping the port
		// that the session's DPoP proof includes in its request URI.
		return DialBroker(ctx, auth, endpoint, &tls.Config{MinVersion: tls.VersionTLS12})
	}
	discovery, err := cloudsession.Dial(auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, nil, options, err
	}
	defer discovery.Close()
	cloudCtx, err := cloudsession.Context(ctx, auth, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, nil, options, err
	}
	discoveryCtx, cancel := context.WithTimeout(cloudCtx, 30*time.Second)
	defer cancel()
	route, err := wcomrelaypb.NewWendyComRelayDiscoveryServiceClient(discovery).Resolve(discoveryCtx, &wcomrelaypb.ResolveRequest{AssetId: device.ConnectionInfo["assetId"]})
	if err != nil {
		return nil, nil, options, err
	}
	conn, callCtx, err := options.Redial(ctx, route.Endpoint)
	return conn, callCtx, options, err
}

// DialBroker opens an authenticated WendyCom broker connection with endpoint-bound DPoP.
func DialBroker(ctx context.Context, auth *config.AuthConfig, endpoint string, tlsConfig *tls.Config) (*grpc.ClientConn, context.Context, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, nil, fmt.Errorf("invalid Lite broker endpoint")
	}
	transport := grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig))
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || !(u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())) {
			return nil, nil, fmt.Errorf("Lite broker endpoint must use HTTPS")
		}
		transport = grpc.WithTransportCredentials(insecure.NewCredentials())
	}
	target := u.Host
	if u.Port() == "" {
		target = net.JoinHostPort(u.Hostname(), "443")
	}
	local := *auth
	local.CloudGRPC = target
	callCtx, err := cloudsession.Context(ctx, &local, cloudaccess.EnsureCloudAccessToken)
	if err != nil {
		return nil, nil, err
	}
	token := cloudsession.TokenProvider(&local, cloudaccess.EnsureCloudAccessToken)
	opts := append([]grpc.DialOption{transport}, cloudrequest.DPoPDialOptions(&local, token)...)
	opts = append(opts, cloudrequest.CorrelationIDDialOptions()...)
	conn, err := grpc.NewClient(target, opts...)
	return conn, callCtx, err
}
