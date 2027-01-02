package enrollflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
)

// ResetPlan is bound to the installed leaf, not merely a hostname.
type ResetPlan struct{ Principal, Fingerprint string }

func PrepareLocalReset(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, device string, resolve AccountResolver) (ResetPlan, error) {
	if conn == nil || conn.Conn == nil || !conn.IsMTLS || conn.IsSessionProxy {
		return ResetPlan{}, errors.New("connect directly to this device on your local network to reset its enrollment")
	}
	var remote peer.Peer
	state, err := pb.NewWendyProvisioningServiceClient(conn.Conn).IsProvisioned(ctx, &pb.IsProvisionedRequest{}, grpc.Peer(&remote))
	if err != nil {
		return ResetPlan{}, err
	}
	return PlanFromPeer(conn, state.GetProvisioned(), &remote, account, organization, device, resolve)
}

func PlanFromPeer(conn *grpcclient.AgentConnection, prov *pb.ProvisionedResponse, remote *peer.Peer, account, organization, device string, resolve AccountResolver) (ResetPlan, error) {
	var plan ResetPlan
	if account == "" || organization == "" || device == "" {
		return plan, errors.New("choose this device's signed-in account first")
	}
	if !prov.GetLocalResetSupported() {
		return plan, errors.New("this Agent does not support local enrollment reset; update the Agent first")
	}
	identity, err := certs.ParsePrincipal(prov.GetPrincipalUri())
	if err != nil || identity.EntityType != certs.EntityAsset || identity.TenantUUID != organization || identity.EntityID != device {
		return plan, errors.New("device enrollment changed; refresh its identity")
	}
	fingerprint, err := PeerFingerprint(conn, remote, identity)
	if err != nil {
		return plan, err
	}
	if resolve == nil {
		return plan, errors.New("a local reset requires an account resolver")
	}
	auth, err := resolve(account, organization)
	if err != nil {
		return plan, err
	}
	if auth == nil || auth.CloudGRPC == "" || auth.CloudGRPC != prov.GetCloudHost() {
		return plan, errors.New("account and device belong to different Cloud servers")
	}
	if err := RequireOperatorLeaf(conn, auth); err != nil {
		return plan, err
	}
	operator, err := certs.ParsePrincipal(conn.CertInfo.CertificatePrincipal())
	if err != nil || operator.EntityType != certs.EntityUser || operator.TenantUUID != identity.TenantUUID {
		return plan, errors.New("local reset requires an operator from this organization")
	}
	return ResetPlan{identity.Principal, fingerprint}, nil
}

// ResetLocal rechecks the confirmed leaf immediately before the
// one-shot mutation. A dropped reply is unconfirmed; it is never retried here.
func ResetLocal(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, device string, expected ResetPlan, resolve AccountResolver) (bool, error) {
	current, err := PrepareLocalReset(ctx, conn, account, organization, device, resolve)
	if err != nil {
		return false, err
	}
	if expected.Principal == "" || expected.Fingerprint == "" || current != expected {
		return false, errors.New("device identity changed since confirmation; no reset was sent")
	}
	return ApplyLocalReset(ctx, conn, current)
}

// ApplyLocalReset submits a verified, user-confirmed plan once. A lost
// acknowledgement must leave all local identity bindings intact.
func ApplyLocalReset(ctx context.Context, conn *grpcclient.AgentConnection, plan ResetPlan) (bool, error) {
	completed, err := SendReset(ctx, conn, plan)
	if err != nil {
		return false, fmt.Errorf("reset was not confirmed; the device may already be unenrolled. Check nearby setup before trying again: %w", err)
	}
	if !completed {
		return false, errors.New("the Agent did not confirm completion; check nearby setup before trying again")
	}
	return true, nil
}

type AccountResolver func(account, organization string) (*config.AuthConfig, error)

func PeerFingerprint(conn *grpcclient.AgentConnection, verifiedPeer *peer.Peer, principal certs.WendyIdentity) (string, error) {
	if conn == nil || !conn.IsMTLS || conn.IsSessionProxy || verifiedPeer == nil {
		return "", fmt.Errorf("v2 unenroll requires a directly verified mTLS device connection; use its LAN hostname/IP")
	}
	tlsInfo, ok := verifiedPeer.AuthInfo.(credentials.TLSInfo)
	if !ok || !tlsInfo.State.HandshakeComplete || len(tlsInfo.State.PeerCertificates) == 0 {
		return "", fmt.Errorf("verified peer certificate unavailable; no mutation performed")
	}
	leaf := tlsInfo.State.PeerCertificates[0]
	peerPrincipal, ok := certs.TenantPrincipalFromCert(leaf)
	if !ok || peerPrincipal != principal.Principal {
		return "", fmt.Errorf("Agent state disagrees with its verified TLS identity")
	}
	digest := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(digest[:]), nil
}

// RequireOperatorLeaf refuses before any Cloud mutation when the Cloud
// operator leaf is not the one the device connection presented: the Agent only
// erases on a reset signed by its mTLS peer, so a renewal or another session
// picked after the dial would let Cloud delete and revoke while the Agent refuses.
func RequireOperatorLeaf(conn *grpcclient.AgentConnection, auth *config.AuthConfig) error {
	if conn == nil || conn.CertInfo == nil || auth == nil || len(auth.Certificates) == 0 || conn.CertInfo.PemCertificate != auth.Certificates[0].PemCertificate {
		return fmt.Errorf("operator certificate changed since the device connection (renewed, or another session selected); rerun to reconnect with it; no mutation performed")
	}
	return nil
}

// SendReset preserves the raw acknowledgement and transport error for
// callers that render their own reset progress.
func SendReset(ctx context.Context, conn *grpcclient.AgentConnection, plan ResetPlan) (bool, error) {
	if conn == nil || conn.Conn == nil || !conn.IsMTLS || conn.IsSessionProxy || plan.Principal == "" || plan.Fingerprint == "" {
		return false, errors.New("a directly verified reset plan is required")
	}
	reply, err := pb.NewWendyProvisioningServiceClient(conn.Conn).Unprovision(ctx, &pb.UnprovisionRequest{LocalOnly: true, ExpectedPrincipalUri: plan.Principal, ExpectedCertificateSha256: plan.Fingerprint})
	return err == nil && reply.GetLocalResetCompleted(), err
}
