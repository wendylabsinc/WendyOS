package services

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollmentproxy"
	"github.com/wendylabsinc/wendy/go/internal/shared/estcacerts"
	"github.com/wendylabsinc/wendy/go/internal/shared/resetcleanup"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// StartACMEProvisioning is separate from the legacy Cloud RPC so older agents
// reject an unsupported method before spending any EAB credentials.
func (s *ProvisioningServiceV2) StartACMEProvisioning(ctx context.Context, req *agentpbv2.StartACMEProvisioningRequest) (*agentpbv2.StartACMEProvisioningResponse, error) {
	cfg := acmeenroll.Config{
		DirectoryURL: req.GetDirectoryUrl(), DeviceID: req.GetDeviceId(),
		EABKeyID: req.GetEabKeyId(), EABHMACKey: req.GetEabHmacKey(),
	}
	md, _ := metadata.FromIncomingContext(ctx)
	if len(md.Get(enrollmentproxy.VersionHeader)) != 0 || len(md.Get(enrollmentproxy.PortHeader)) != 0 {
		dialer, remote, err := offlineUSBPeer(ctx)
		if err != nil {
			return nil, err
		}
		client, err := offlineEnrollmentClient(dialer, remote, md)
		if err != nil {
			return nil, err
		}
		defer client.CloseIdleConnections()
		cfg.HTTPClient = client
		bake, err := s.readStagedACME(s.stagedACMEPath)
		if err == nil {
			if cfg.EABKeyID != "" || cfg.EABHMACKey != "" || cfg.DeviceID != bake.DeviceID ||
				cfg.DirectoryURL != bake.DirectoryURL || req.GetCloudHost() != bake.CloudHost {
				return nil, status.Error(codes.FailedPrecondition, "offline enrollment must use the existing staged device identity")
			}
			if err := probeOfflineACME(ctx, client, bake.DirectoryURL); err != nil {
				return nil, err
			}
			bake.HTTPClient = client
			return s.applyStagedACME(ctx, s.stagedACMEPath, bake)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return s.startACMEProvisioning(ctx, cfg, req.GetCloudHost())
}

func (s *ProvisioningServiceV2) startACMEProvisioning(ctx context.Context, cfg acmeenroll.Config, cloudHost string) (*agentpbv2.StartACMEProvisioningResponse, error) {
	if err := cfg.Validate(); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid ACME enrollment config: %v", err)
	}
	if cloudHost == "" {
		return nil, status.Error(codes.InvalidArgument, "cloud host is required")
	}
	svc := s.v1
	svc.mu.Lock()
	locked := true
	defer func() {
		if locked {
			svc.mu.Unlock()
		}
	}()
	if svc.resetRecoveryErr != nil {
		return nil, status.Error(codes.FailedPrecondition, "explicit local recovery required before enrollment")
	}
	if svc.resetCleanupErr != nil {
		return nil, resetcleanup.Refusal(codes.FailedPrecondition, "reset resource cleanup must finish before enrollment", svc.resetCleanupErr)
	}
	if svc.resetRestartPending {
		return nil, status.Error(codes.FailedPrecondition, "agent must restart after reset before enrollment")
	}
	if svc.enrolled {
		return nil, status.Error(codes.FailedPrecondition, "agent is already provisioned")
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	tenant, issuerEndpoint := estcacerts.LiteIssuerEndpoint(cfg.DirectoryURL)
	var liteBundle string
	if issuerEndpoint != nil {
		var err error
		liteBundle, err = fetchLiteIssuers(ctx, issuerEndpoint, cfg.HTTPClient)
		if err != nil {
			svc.logger.Warn("Lite CA discovery unavailable during enrollment", zap.Error(err))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	// pki-core accepts ML-DSA-65 for tier A/B and refuses it for tier C by the
	// token's profile; the agent never chooses by tier (sem 2026-10-20 21:29).
	keyPEM, err := svc.loadOrGenerateKey(true)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "loading device key: %v", err)
	}
	// A lost key makes the newly issued certificate unusable. Check persistence
	// before ACME can consume the one-time EAB.
	stored, err := os.ReadFile(filepath.Join(svc.configPath, "device-key.pem"))
	if err != nil || !bytes.Equal(stored, keyPEM) {
		return nil, status.Error(codes.Internal, "device key could not be persisted; enrollment has not started")
	}
	leaf, chain, err := acmeEnrollDevice(ctx, cfg, filepath.Join(svc.configPath, "acme-account-key.pem"), keyPEM)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "enrolling with PKI: %v", err)
	}
	if chain == "" {
		return nil, status.Error(codes.Internal, "PKI returned no certificate chain for device mTLS")
	}
	principal, _ := cfg.PrincipalURI()
	if liteBundle != "" {
		var err error
		liteBundle, err = validatedLiteIssuers(liteBundle, chain, tenant)
		if err != nil {
			svc.logger.Warn("Lite CA bundle did not validate during enrollment", zap.Error(err))
		}
	}
	state := &provisioningState{
		Enrolled: true, CloudHost: cloudHost, CertPEM: leaf, ChainPEM: chain,
		PrincipalURI: principal, ACMEDirectoryURL: cfg.DirectoryURL, LitePeerIssuers: liteBundle,
	}
	complete, err := svc.persistProvisioning(state, keyPEM)
	if err != nil {
		return nil, err
	}
	locked = false
	svc.mu.Unlock()
	complete()
	return &agentpbv2.StartACMEProvisioningResponse{PrincipalUri: principal}, nil
}

var acmeEnrollDevice = acmeenroll.Enroll
