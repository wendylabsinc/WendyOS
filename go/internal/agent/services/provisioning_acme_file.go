package services

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"go.uber.org/zap"
	"golang.org/x/crypto/acme"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// StagedACMEEnrollmentPath is the first-boot handoff on the config partition.
const StagedACMEEnrollmentPath = "/config/acme-enrollment.json"

type stagedACMEEnrollment struct {
	acmeenroll.Config
	CloudHost string `json:"cloudHost"`
}

func (s *ProvisioningServiceV2) stagedAttemptPath() string {
	return filepath.Join(s.v1.configPath, "acme-first-boot-attempt.json")
}

func (s *ProvisioningServiceV2) readStagedACME(path string) (*stagedACMEEnrollment, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, status.Error(codes.Unavailable, "cannot read baked ACME enrollment file")
	}
	if _, err := os.Stat(filepath.Join(s.v1.configPath, enrollmentFileName)); !errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.FailedPrecondition, "baked ACME enrollment retained: conflicting legacy enrollment file or unreadable state")
	}
	var bake stagedACMEEnrollment
	// Parse errors can include secret input.
	if json.Unmarshal(data, &bake) != nil || bake.Config.Validate() != nil || bake.CloudHost == "" {
		return nil, status.Error(codes.FailedPrecondition, "invalid baked ACME enrollment file retained")
	}
	if _, err := os.Stat(s.stagedAttemptPath()); !errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.FailedPrecondition, "baked ACME enrollment retained: previous attempt requires coordinated recovery")
	}
	return &bake, nil
}

// ApplyACMEEnrollmentFile waits for the public directory before attempting
// issuance. Call after OnProvisioned is installed.
func (s *ProvisioningServiceV2) ApplyACMEEnrollmentFile(ctx context.Context, path string) {
	svc := s.v1
	if _, _, _, enrolled := svc.ProvisioningInfo(); enrolled {
		return
	}
	bake, err := s.readStagedACME(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		svc.logger.Warn(status.Convert(err).Message())
		return
	}
	svc.logger.Info("Waiting for network connectivity before first-boot enrollment")
	waitCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.stagedACMEFinished, cancel)
	err = waitForFirstBootACME(waitCtx, bake.DirectoryURL, svc.logger)
	stop()
	cancel()
	if err != nil || ctx.Err() != nil {
		return
	}
	if _, _, _, enrolled := svc.ProvisioningInfo(); enrolled {
		svc.logger.Warn("Baked ACME enrollment not used: the device was enrolled by another request while waiting for network; credential retained")
		return
	}
	if _, err := s.applyStagedACME(ctx, path, bake); err != nil {
		// Upstream errors are not guaranteed secret-free.
		svc.logger.Warn("Baked ACME enrollment failed. Credential retained")
	}
}

func (s *ProvisioningServiceV2) applyStagedACME(ctx context.Context, path string, bake *stagedACMEEnrollment) (*agentpbv2.StartACMEProvisioningResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	svc := s.v1
	if err := os.MkdirAll(svc.configPath, 0o700); err != nil {
		return nil, status.Error(codes.Internal, "cannot persist baked ACME enrollment attempt")
	}
	// Claim the staged credential across both first boot and the USB RPC.
	// Preserve this marker after uncertainty so a restart cannot spend it twice.
	f, err := os.OpenFile(s.stagedAttemptPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, status.Error(codes.FailedPrecondition, "baked ACME enrollment retained: previous attempt requires coordinated recovery")
	}
	if err != nil {
		return nil, status.Error(codes.Internal, "cannot persist baked ACME enrollment attempt")
	}
	defer s.finishStagedACME()
	principal, _ := bake.Config.PrincipalURI()
	metadata, _ := json.Marshal(struct {
		PrincipalURI string `json:"principalURI"`
	}{principal})
	_, writeErr := f.Write(metadata)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return nil, status.Error(codes.Internal, "cannot persist baked ACME enrollment attempt")
	}
	// Fsync the directory too, so power loss cannot permit duplicate issuance.
	dir, err := os.Open(svc.configPath)
	if err != nil {
		return nil, status.Error(codes.Internal, "cannot persist baked ACME enrollment attempt directory")
	}
	syncErr = dir.Sync()
	closeErr = dir.Close()
	if syncErr != nil || closeErr != nil {
		return nil, status.Error(codes.Internal, "cannot persist baked ACME enrollment attempt directory")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	resp, err := s.startACMEProvisioning(ctx, bake.Config, bake.CloudHost)
	if err != nil {
		return nil, status.Error(status.Code(err), "staged enrollment failed. The credential was retained and automatic retry is blocked")
	}
	if err := os.Remove(path); err != nil {
		svc.logger.Warn("Baked ACME enrollment completed but credential file could not be removed")
	}
	svc.logger.Info("Baked ACME enrollment completed", zap.String("principalURI", principal))
	return resp, nil
}

var waitForFirstBootACME = func(ctx context.Context, directoryURL string, logger *zap.Logger) error {
	return waitForACMEDirectory(ctx, directoryURL, 5*time.Second, logger)
}

// acmeDirectoryLogInterval bounds how often an unchanged probe failure is
// logged while the device waits for network.
const acmeDirectoryLogInterval = 5 * time.Minute

// Only public directory GETs are retried. Once issuance starts, an uncertain
// result still requires coordinated recovery rather than another redemption.
//
// Each new failure reason is logged, and an unchanged one again every
// acmeDirectoryLogInterval: a wrong directory URL, a non-ACME response or a
// TLS failure from an unset clock must not read as "no network". The probe
// sends no credential, so its error carries only the public directory URL.
func waitForACMEDirectory(ctx context.Context, directoryURL string, retryDelay time.Duration, logger *zap.Logger) error {
	failures := 0
	lastReason := ""
	var lastLogged time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		client := &acme.Client{DirectoryURL: directoryURL}
		_, err := client.Discover(probeCtx)
		cancel()
		if err == nil {
			if failures > 0 {
				logger.Info("ACME directory reachable; starting first-boot enrollment", zap.Int("failedProbes", failures))
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures++
		if reason := err.Error(); reason != lastReason || time.Since(lastLogged) >= acmeDirectoryLogInterval {
			logger.Info("ACME directory not reachable yet; retrying", zap.Int("failedProbes", failures), zap.Error(err))
			lastReason, lastLogged = reason, time.Now()
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
