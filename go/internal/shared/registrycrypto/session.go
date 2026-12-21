package registrycrypto

import (
	"bytes"
	"crypto/mldsa"
	"crypto/x509"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Sessions and approval (WDY-4375, service-protos registry.proto
// KeyDirectoryService and RecipientKey; conformance/registry, session
// approval): the subset LTE readers need. Each operator key is a session; a
// user key is wrapped to only when its approval chain verifies here.

const (
	approvalPrefix = "wendy-session-approval-v1"
	// MaxMachineName bounds RegisterEncryptionKeyRequest.machine_name.
	MaxMachineName = 64
)

// Refusal is an error with a stable code a client can act on; Error() is the
// user-facing text.
type Refusal struct {
	Code string
	Text string
}

func (r *Refusal) Error() string { return r.Text }

func refuse(code, text string) error { return &Refusal{Code: code, Text: text} }

// Refusal codes.
const (
	CodeApprovalConflict  = "approval-conflict"
	CodeNotRegistered     = "not-registered"
	CodeNotApproved       = "not-approved"
	CodeTargetInvalid     = "target-invalid"
	CodeRootExists        = "root-exists"
	CodeReaderNotApproved = "reader-not-approved"
	CodeDeviceKey         = "device-key"
	CodeReportInvalid     = "report-invalid"
	CodeReportStale       = "report-stale"
	CodeNoWrap            = "no-wrap"
)

// SessionCAs are the CA certificates of the operator's own chain, which
// pki-core issued at sign-in: the anchors a served registration or a
// device-signed report must chain to. Cloud and the page never supply them.
func SessionCAs(chainPEM string) ([]*x509.Certificate, error) {
	chain, _ := certs.ParseCertsFromPEM([]byte(chainPEM))
	var cas []*x509.Certificate
	for _, c := range chain {
		if c.BasicConstraintsValid && c.IsCA {
			cas = append(cas, c)
		}
	}
	if len(cas) == 0 {
		return nil, errors.New("the operator session has no CA chain to verify keys against; sign in again")
	}
	return cas, nil
}

// anchored runs verify against each anchor and returns the first success.
func anchored[T any](anchors []*x509.Certificate, verify func(*x509.Certificate) (T, error)) (T, error) {
	var zero T
	err := errors.New("no trust anchors")
	for _, a := range anchors {
		var v T
		if v, err = verify(a); err == nil {
			return v, nil
		}
	}
	return zero, err
}

// SignApproval signs a SessionApproval with the approving session's approval
// key and returns it as carried in ApproveSessionRequest.
func SignApproval(key *mldsa.PrivateKey, a *cloudpbv2.SessionApproval) (*cloudpbv2.SignedSessionApproval, error) {
	statement, err := proto.Marshal(a)
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(nil, append([]byte(approvalPrefix), statement...), &mldsa.Options{})
	if err != nil {
		return nil, err
	}
	return &cloudpbv2.SignedSessionApproval{Statement: statement, Signature: sig}, nil
}

// OpenApproval verifies a signed approval with approvalPublicKey (FIPS 204
// encoding) over the received statement bytes, then decodes it. A statement
// with unknown or repeated fields is refused.
func OpenApproval(s *cloudpbv2.SignedSessionApproval, approvalPublicKey []byte) (*cloudpbv2.SessionApproval, error) {
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), approvalPublicKey)
	if err != nil {
		return nil, err
	}
	if s == nil || mldsa.Verify(pub, append([]byte(approvalPrefix), s.GetStatement()...), s.GetSignature(), nil) != nil {
		return nil, errors.New("session approval signature does not verify")
	}
	seen := map[protowire.Number]bool{}
	for b := s.GetStatement(); len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || seen[num] {
			return nil, errors.New("session approval statement is malformed")
		}
		seen[num] = true
		m := protowire.ConsumeFieldValue(num, typ, b[n:])
		if m < 0 {
			return nil, errors.New("session approval statement is malformed")
		}
		b = b[n+m:]
	}
	var a cloudpbv2.SessionApproval
	if err := proto.Unmarshal(s.GetStatement(), &a); err != nil || len(a.ProtoReflect().GetUnknown()) != 0 {
		return nil, errors.New("session approval statement is malformed")
	}
	return &a, nil
}

// Recipient is one verified RecipientKey.
type Recipient struct {
	Principal string `json:"principal"`
	KeyID     string `json:"keyId"`
	PublicKey []byte `json:"-"`
	Device    bool   `json:"device"`
	// User keys: Approved when the approval chain verifies to RootKeyID.
	Approved          bool      `json:"approved"`
	RootKeyID         string    `json:"rootKeyId,omitempty"`
	MachineName       string    `json:"machineName,omitempty"`
	RegisteredAt      time.Time `json:"registeredAt"`
	approvalPublicKey []byte
	approval          *cloudpbv2.SignedSessionApproval
}

// RecipientStatus is why a key may or may not be wrapped to.
const (
	StatusDevice   = "device"
	StatusApproved = "approved"
	StatusWaiting  = "waiting"
	// StatusConflict: the user's approved keys chain to two roots; every key
	// of that user is refused (RecipientKey).
	StatusConflict = "conflict"
)

// Status is the recipient's status for display and wrapping decisions.
func (r Recipient) Status(conflicted map[string]bool) string {
	switch {
	case r.Device:
		return StatusDevice
	case conflicted[r.Principal]:
		return StatusConflict
	case r.Approved:
		return StatusApproved
	}
	return StatusWaiting
}

// VerifyRecipients verifies every key of resp against anchors (SessionCAs)
// and the approval chains of user keys. It returns the live keys that
// verified, in order, and the user principals whose approved keys chain to
// more than one root. Keys that do not verify are left out: they are never
// wrapped to. Approvers (resp.approvers) are used for chains only.
func VerifyRecipients(resp *cloudpbv2.GetRecipientKeysResponse, anchors []*x509.Certificate, organizationID string) ([]Recipient, map[string]bool) {
	verify := func(k *cloudpbv2.RecipientKey) (Recipient, bool) {
		r, err := anchored(anchors, func(a *x509.Certificate) (Recipient, error) {
			payload, iat, err := verifySigned(k.GetRegistration(), k.GetChainDer(), a, k.GetPrincipal(), organizationID, registrationPayloadType, registerOperation(k.GetPrincipal()), time.Now())
			if err != nil {
				return Recipient{}, err
			}
			req, err := registered(payload, organizationID)
			if err != nil {
				return Recipient{}, err
			}
			id, _ := certs.ParsePrincipal(k.GetPrincipal())
			return Recipient{
				Principal: k.GetPrincipal(), KeyID: KeyID(req.GetPublicKey()), PublicKey: req.GetPublicKey(),
				Device: id.EntityType == certs.EntityAsset, MachineName: req.GetMachineName(), RegisteredAt: iat,
				approvalPublicKey: req.GetApprovalPublicKey(), approval: k.GetApproval(),
			}, nil
		})
		return r, err == nil
	}
	var live []Recipient
	byUser := map[string]map[string]*Recipient{}
	add := func(r *Recipient) {
		if r.Device {
			return
		}
		if byUser[r.Principal] == nil {
			byUser[r.Principal] = map[string]*Recipient{}
		}
		byUser[r.Principal][r.KeyID] = r
	}
	for _, k := range resp.GetKeys() {
		if r, ok := verify(k); ok {
			live = append(live, r)
		}
	}
	var approvers []Recipient
	for _, k := range resp.GetApprovers() {
		if r, ok := verify(k); ok && !r.Device {
			approvers = append(approvers, r)
		}
	}
	for i := range approvers {
		add(&approvers[i])
	}
	for i := range live {
		add(&live[i]) // a live key wins over an approver entry of the same id
	}
	conflicted := map[string]bool{}
	for user, keys := range byUser {
		roots := map[string]bool{}
		for _, r := range keys {
			if root := rootOf(r, keys, organizationID, map[string]bool{}); root != "" {
				r.Approved, r.RootKeyID = true, root
				roots[root] = true
			}
		}
		conflicted[user] = len(roots) > 1
	}
	for i := range live {
		if k := byUser[live[i].Principal][live[i].KeyID]; k != nil {
			live[i].Approved, live[i].RootKeyID = k.Approved, k.RootKeyID
		}
	}
	return live, conflicted
}

// rootOf follows r's approval to its root and returns the root's key id, or
// "" when the chain does not verify.
func rootOf(r *Recipient, keys map[string]*Recipient, organizationID string, seen map[string]bool) string {
	if r.approval == nil || seen[r.KeyID] {
		return ""
	}
	seen[r.KeyID] = true
	for _, signer := range keys {
		if len(signer.approvalPublicKey) == 0 {
			continue
		}
		a, err := OpenApproval(r.approval, signer.approvalPublicKey)
		if err != nil {
			continue
		}
		if a.GetOrganizationId() != organizationID || a.GetUser() != r.Principal || a.GetKeyId() != r.KeyID || a.GetApproverKeyId() != signer.KeyID {
			return ""
		}
		if signer.KeyID == r.KeyID {
			return r.KeyID
		}
		return rootOf(signer, keys, organizationID, seen)
	}
	return ""
}

func registerOperation(principal string) string {
	id, err := certs.ParsePrincipal(principal)
	if err != nil {
		return ""
	}
	return map[string]string{certs.EntityAsset: registerDeviceKey, certs.EntityUser: registerUserKey}[id.EntityType]
}

// registered decodes and checks a registration payload (registeredKey).
func registered(payload []byte, organizationID string) (*cloudpbv2.RegisterEncryptionKeyRequest, error) {
	if _, err := registeredKey(payload, organizationID); err != nil {
		return nil, err
	}
	var req cloudpbv2.RegisterEncryptionKeyRequest
	if err := proto.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	if len(req.GetMachineName()) > MaxMachineName || !utf8.ValidString(req.GetMachineName()) {
		return nil, errors.New("registration machine name is invalid")
	}
	if len(req.GetApprovalPublicKey()) > 0 {
		if _, err := mldsa.NewPublicKey(mldsa.MLDSA65(), req.GetApprovalPublicKey()); err != nil {
			return nil, fmt.Errorf("registration approval key: %w", err)
		}
	}
	return &req, nil
}

// ApproveSession signs the approval of targetKeyID, a session of me (the
// signed-in user), by this session (myKeyID, approvalKey), after verifying
// resp (GetRecipientKeys for me) against anchors. The target must be a
// verified waiting key of me. This session approves itself (the root) only
// when no key of me verifies approved and resp lists no approvers; otherwise
// it must itself verify approved. It returns ApproveSessionRequest bytes for
// the caller to sign. The caller has shown the target's machine name and
// registration time to its operator, who confirmed.
func ApproveSession(resp *cloudpbv2.GetRecipientKeysResponse, anchors []*x509.Certificate, organizationID, me, myKeyID, targetKeyID string, approvalKey *mldsa.PrivateKey) ([]byte, error) {
	keys, conflicted := VerifyRecipients(resp, anchors, organizationID)
	if conflicted[me] {
		return nil, refuse(CodeApprovalConflict, "Your approved sessions chain to two roots; ask an organization admin")
	}
	var mine, target *Recipient
	anyApproved := len(resp.GetApprovers()) > 0
	for i, k := range keys {
		if k.Principal != me {
			continue
		}
		anyApproved = anyApproved || k.Approved
		if k.KeyID == myKeyID {
			mine = &keys[i]
		}
		if k.KeyID == targetKeyID {
			target = &keys[i]
		}
	}
	switch {
	case mine == nil:
		return nil, refuse(CodeNotRegistered, "This browser's session key is not registered or does not verify")
	case !bytes.Equal(mine.approvalPublicKey, approvalKey.PublicKey().Bytes()):
		return nil, refuse(CodeNotRegistered, "This browser's approval key is not the registered one; register this session again")
	case target == nil:
		return nil, refuse(CodeTargetInvalid, "The session to approve is not a verified session of yours")
	case target.Approved:
		return nil, refuse(CodeTargetInvalid, "The session is already approved")
	case len(target.approvalPublicKey) == 0:
		return nil, refuse(CodeTargetInvalid, "The session has no approval key and cannot be approved")
	case target == mine && anyApproved:
		return nil, refuse(CodeRootExists, "Another session of yours is approved; approve this one from there")
	case target != mine && !mine.Approved:
		return nil, refuse(CodeNotApproved, "This browser's session is not approved")
	}
	signed, err := SignApproval(approvalKey, &cloudpbv2.SessionApproval{OrganizationId: organizationID, User: me, KeyId: targetKeyID, ApproverKeyId: myKeyID})
	if err != nil {
		return nil, err
	}
	return proto.Marshal(&cloudpbv2.ApproveSessionRequest{OrganizationId: organizationID, Approval: signed})
}
