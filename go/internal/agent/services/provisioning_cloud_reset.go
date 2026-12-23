package services

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/clockskew"
	"github.com/wendylabsinc/wendy/go/internal/shared/unenrollproof"
	agentpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func validateResetBinding(record *unenrollproof.Completion) error {
	identity, err := certs.ParsePrincipal(record.Principal)
	if err != nil || identity.EntityType != certs.EntityAsset {
		return fmt.Errorf("invalid reset identity")
	}
	if record.Cloud == "" || len(record.CloudDeletion) == 0 || len(record.CloudDeletion) > 4096 {
		return fmt.Errorf("invalid Cloud deletion evidence size/endpoint")
	}
	id, err := uuid.Parse(record.AssetID)
	if err != nil || id.String() != record.AssetID {
		return fmt.Errorf("invalid reset asset UUID")
	}
	var deleted cloudpbv2.DeletedAsset
	if err := proto.Unmarshal(record.CloudDeletion, &deleted); err != nil {
		return err
	}
	// SECURITY: Authorization time was established by fresh signed evidence.
	// Recovery uses that saved epoch, never the current wall clock as authority.
	at := record.AuthorizationTime()
	if record.Version == 1 {
		at = at.Add(time.Second)
	}
	if deleted.GetId() == "" || deleted.GetId() != record.AssetID || deleted.GetOrganizationId() != identity.TenantUUID || deleted.GetDeviceId() != identity.EntityID || deleted.GetDeletedAt() == nil || deleted.GetDeletedAt().CheckValid() != nil || unenrollproof.DeletionPrecedes(deleted.GetDeletedAt().AsTime(), at) != nil {
		return fmt.Errorf("invalid exact Cloud deletion binding")
	}
	return nil
}
func (s *ProvisioningService) readProvisioningState() (*provisioningState, error) {
	raw, err := os.ReadFile(s.statePath())
	if err != nil {
		return nil, err
	}
	// Older writers could leave a zero-byte file after an interrupted write.
	// Like an absent file, it contains no enrollment or reset authorization.
	// Leave all credentials untouched and allow a new enrollment to replace it.
	// Nonempty invalid JSON must still fail closed, including truncated resets.
	if len(raw) == 0 {
		return &provisioningState{}, nil
	}
	var state provisioningState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, err
	}
	if (state.LocalReset != nil && state.LocalReset.Status == unenrollmentPending) || (state.Unenrollment != nil && state.Unenrollment.Status == unenrollmentPending) {
		file, fileErr := os.Lstat(s.statePath())
		directory, directoryErr := os.Stat(s.configPath)
		if fileErr != nil || directoryErr != nil || !trustedResetStorage(file, directory) {
			return nil, fmt.Errorf("pending reset state is not protected local authority; keys retained")
		}
	}
	return &state, nil
}

// SECURITY: This validates only the Agent's root-owned 0600 provisioning state,
// written after operator mTLS and exact installed-leaf checks. Pending evidence
// is re-bound to that installed identity below. It is not a verifier of remote
// device identity: CLI receipt recovery separately anchors the historical leaf
// to its configured roots before trusting a public status response.
func validateUnenrollmentState(state *provisioningState) (*unenrollproof.Completion, error) {
	if state.LocalReset != nil {
		return nil, fmt.Errorf("local reset cannot carry Cloud completion evidence")
	}
	if state.Unenrollment == nil {
		return nil, fmt.Errorf("reset authorization absent")
	}
	record, _, err := unenrollproof.ReadCompletion(state.Unenrollment.Receipt)
	if err != nil {
		return nil, err
	}
	if err := validateResetBinding(record); err != nil {
		return nil, err
	}
	switch state.Unenrollment.Status {
	case unenrollmentPending:
		if record.Version != 2 || len(record.CloudAuthorization) == 0 || len(record.CloudVerificationKey) == 0 {
			return nil, fmt.Errorf("pending reset lacks authenticated Cloud authority; keys retained")
		}
		if !state.Enrolled || state.PrincipalURI != record.Principal || state.CloudHost != record.Cloud || state.KeyPEM != "" {
			return nil, fmt.Errorf("reset authorization disagrees with enrollment state")
		}
		leaves, _ := certs.ParseCertsFromPEM([]byte(state.CertPEM))
		if len(leaves) == 0 || unenrollproof.Fingerprint(leaves[0]) != record.Fingerprint {
			return nil, fmt.Errorf("reset authorization certificate changed")
		}
	case unenrollmentCompleted:
		if state.Enrolled || state.CloudHost != "" || state.OrgID != 0 || state.AssetID != 0 || state.PrincipalURI != "" || state.KeyPEM != "" || state.CertPEM != "" || state.ChainPEM != "" || state.ACMEDirectoryURL != "" {
			return nil, fmt.Errorf("completed reset retains enrollment state")
		}
	default:
		return nil, fmt.Errorf("unknown reset recovery status")
	}
	return record, nil
}

func (s *ProvisioningService) pendingCloudReset() (*unenrollproof.Completion, error) {
	state, err := s.readProvisioningState()
	if err != nil {
		return nil, err
	}
	record, err := validateUnenrollmentState(state)
	if err != nil {
		return nil, err
	}
	if state.Unenrollment.Status != unenrollmentPending {
		return nil, fmt.Errorf("reset authorization is not pending")
	}
	return record, nil
}
func syncResetDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
func (s *ProvisioningService) finishCloudReset() error {
	// provisioning.json must survive every partial credential removal. Only
	// after cleanup and directory sync do we replace it with minimal public
	// completed state; a crash earlier leaves the signed pending authorization.
	state, err := s.readProvisioningState()
	if err != nil {
		return err
	}
	if _, err := validateUnenrollmentState(state); err != nil {
		return err
	}
	if state.Unenrollment.Status != unenrollmentPending {
		return fmt.Errorf("reset authorization is not pending")
	}
	if err := syncResetDirectory(s.configPath); err != nil {
		return err
	}
	if err := s.clearCredentialFiles(); err != nil {
		return err
	}
	if err := syncResetDirectory(s.configPath); err != nil {
		return err
	}
	return s.saveState(&provisioningState{Unenrollment: &unenrollmentState{
		Status: unenrollmentCompleted, Receipt: state.Unenrollment.Receipt,
	}})
}
func (s *ProvisioningService) recoverProvisioningReset() error {
	state, err := s.readProvisioningState()
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if state.LocalReset != nil {
		if err := validateLocalResetState(state); err != nil {
			return err
		}
		if state.LocalReset.Status == unenrollmentPending {
			return s.finishLocalReset()
		}
		return syncResetDirectory(s.configPath)
	}
	if state.Unenrollment == nil {
		return nil
	}
	if _, err := validateUnenrollmentState(state); err != nil {
		return err
	}
	if state.Unenrollment.Status == unenrollmentPending {
		return s.finishCloudReset()
	}
	return syncResetDirectory(s.configPath)
}
func (s *ProvisioningService) cloudCompletion() ([]byte, error) {
	state, err := s.readProvisioningState()
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if state.Unenrollment == nil {
		return nil, nil
	}
	if _, err := validateUnenrollmentState(state); err != nil {
		return nil, err
	}
	if state.Unenrollment.Status != unenrollmentCompleted {
		return nil, fmt.Errorf("reset recovery is still pending")
	}
	return state.Unenrollment.Receipt, nil
}
func (s *ProvisioningServiceV2) cloudUnprovision(ctx context.Context, req *agentpbv2.UnprovisionRequest) (*agentpbv2.UnprovisionResponse, error) {
	svc := s.v1
	svc.unenrollmentMu.Lock() // serialization only; no ACME calls
	defer svc.unenrollmentMu.Unlock()
	svc.mu.Lock()
	if err := ctx.Err(); err != nil {
		svc.mu.Unlock()
		return nil, status.FromContextError(err).Err()
	}
	// Check the authenticated caller before doing network work. Wall time is not
	// reset authority; recheck validity against fresh signed bounds afterwards.
	if err := svc.requirePKIOperator(ctx); err != nil {
		svc.mu.Unlock()
		return nil, err
	}
	if !svc.enrolled || req.GetExpectedPrincipalUri() != svc.principalURI || req.GetExpectedCertificateSha256() != svc.certificateFingerprintLocked() {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "exact installed identity required; keys retained")
	}
	if svc.trustedTime == nil {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "fresh authenticated time required; keys retained")
	}
	if len(req.GetCloudResetAuthorization()) == 0 {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "Cloud-signed reset authorization required; keys retained")
	}
	cloud := svc.cloudHost
	caller, _ := peer.FromContext(ctx)
	operator := caller.AuthInfo.(credentials.TLSInfo).State.PeerCertificates[0]
	// Do not hold provisioning state across network I/O. Revalidate the caller
	// and exact installed identity after acquiring time; no floor file is used.
	svc.mu.Unlock()
	window, timeErr := svc.trustedTime(ctx)
	var cloudKey []byte
	var authorizationErr error
	if timeErr == nil {
		cloudKey, authorizationErr = svc.verifyCloudReset(ctx, req.GetCloudResetAuthorization(), cloud, req.GetExpectedPrincipalUri(), req.GetExpectedCertificateSha256(), req.GetCloudDeletion(), operator, window.Earliest, window.Latest)
	}
	svc.mu.Lock()
	if err := ctx.Err(); err != nil {
		svc.mu.Unlock()
		return nil, status.FromContextError(err).Err()
	}
	if timeErr == nil {
		// Suspend-inclusive: the HTTPS fetch and lock wait may span a suspend.
		window, timeErr = window.Advance()
	}
	if timeErr != nil || window.Earliest.IsZero() || window.Latest.Before(window.Earliest) {
		svc.mu.Unlock()
		svc.logger.Warn("Cloud reset refused: no fresh authenticated time; keys retained", zap.Error(timeErr))
		return nil, status.Error(codes.FailedPrecondition, "fresh authenticated time required; keys retained")
	}
	if err := svc.requirePKIOperator(ctx, window); err != nil {
		svc.mu.Unlock()
		return nil, err
	}
	if !svc.enrolled || svc.cloudHost != cloud || req.GetExpectedPrincipalUri() != svc.principalURI || req.GetExpectedCertificateSha256() != svc.certificateFingerprintLocked() {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "installed identity changed during authorization verification; keys retained")
	}
	if authorizationErr == nil {
		authorizationErr = unenrollproof.VerifySavedCloudReset(req.GetCloudResetAuthorization(), cloudKey, cloud, svc.principalURI, req.GetExpectedCertificateSha256(), req.GetCloudDeletion(), operator, window.Earliest, window.Latest)
	}
	if authorizationErr != nil {
		svc.mu.Unlock()
		// The caller only sees the generic refusal. Record which check failed
		// (Cloud key fetch, freshness, deletion time) so the journal can say.
		svc.logger.Warn("Cloud reset refused: authorization not verified; keys retained",
			zap.Error(authorizationErr), zap.Time("earliest", window.Earliest), zap.Time("latest", window.Latest))
		// A clock refusal names only the two times, so the caller sees it.
		var skew *clockskew.Error
		var issued *unenrollproof.ClockSkewError
		if errors.As(authorizationErr, &skew) || errors.As(authorizationErr, &issued) {
			return nil, status.Errorf(codes.FailedPrecondition, "independently verified Cloud reset authorization required: %v; keys retained", authorizationErr)
		}
		return nil, status.Error(codes.FailedPrecondition, "independently verified Cloud reset authorization required; keys retained")
	}
	leaves, _ := certs.ParseCertsFromPEM([]byte(svc.certPEM))
	chain, _ := certs.ParseCertsFromPEM([]byte(svc.chainPEM))
	if len(leaves) == 0 {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "installed certificate unavailable")
	}
	issuer, err := unenrollproof.Issuer(leaves[0], chain)
	if err == nil {
		err = unenrollproof.VerifyRevocation(req.GetRevocationProof(), leaves[0], issuer, window.Earliest)
		if err == nil {
			err = unenrollproof.VerifyRevocation(req.GetRevocationProof(), leaves[0], issuer, window.Latest)
		}
	}
	if err != nil {
		svc.mu.Unlock()
		// The CLI reuses one revocation proof across its retries, so a stale
		// or too-new proof is refused every time; the journal says why.
		svc.logger.Warn("Cloud reset refused: revocation evidence not verified; keys retained",
			zap.Error(err), zap.Time("earliest", window.Earliest), zap.Time("latest", window.Latest))
		return nil, status.Error(codes.FailedPrecondition, "authenticated installed-leaf revocation evidence required; keys retained")
	}
	var deleted cloudpbv2.DeletedAsset
	if err := proto.Unmarshal(req.GetCloudDeletion(), &deleted); err != nil {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "typed Cloud deletion evidence required")
	}
	if deleted.GetDeletedAt() == nil {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "Cloud deletion must precede the authenticated time interval; keys retained")
	}
	if err := unenrollproof.DeletionPrecedes(deleted.GetDeletedAt().AsTime(), window.Earliest); err != nil {
		svc.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "Cloud deletion must precede the authenticated time interval: %v; keys retained", err)
	}
	record := unenrollproof.Completion{Version: 2, Principal: svc.principalURI, Cloud: svc.cloudHost, AssetID: deleted.GetId(), Fingerprint: req.GetExpectedCertificateSha256(), AuthorizedAt: window.Latest.Unix(), AuthorizedAtNanos: window.Latest.UnixNano(), Certificate: leaves[0].Raw, Chain: svc.chainPEM, Revocation: req.GetRevocationProof(), CloudDeletion: req.GetCloudDeletion(), CloudAuthorization: req.GetCloudResetAuthorization(), CloudVerificationKey: cloudKey, ResetOperator: operator.Raw}
	if err := validateResetBinding(&record); err != nil {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "exact Cloud deletion binding required; keys retained")
	}
	pair, err := certs.TLSKeyPair(svc.certPEM, svc.chainPEM, string(svc.keyPEM))
	if err != nil {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "completion signing key unavailable; keys retained")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		svc.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "completion signing key unsupported")
	}
	receipt, err := unenrollproof.SignCompletion(record, signer)
	if err == nil {
		var state *provisioningState
		state, err = svc.readProvisioningState()
		if err == nil {
			state.KeyPEM = ""
			state.Unenrollment = &unenrollmentState{Status: unenrollmentPending, Receipt: receipt}
			if _, err = validateUnenrollmentState(state); err == nil {
				err = svc.saveState(state)
			}
		}
	}
	svc.mu.Unlock()
	if err != nil {
		return nil, status.Error(codes.Internal, "durable reset authorization failed; keys retained")
	}
	if _, err := svc.unprovision(req.GetExpectedPrincipalUri(), req.GetExpectedCertificateSha256()); err != nil {
		return nil, err
	}
	return &agentpbv2.UnprovisionResponse{UnenrollmentCompletion: receipt}, nil
}
