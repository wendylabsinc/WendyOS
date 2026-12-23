package services

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpbv2 "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// The postbox-relayed LTE statements (wendycloud/v2/lte.proto): an operator
// signs an LteModemIntent or LteModemRemoval for this device; the agent
// verifies it like every relayed statement, then applies it to its sealed
// LTE store. Outcomes are audit only: an LTE binding is not an app.

var lteUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// lteResource is the descriptor's target.resource for SetLteIntent and
// RemoveLteIntent (conformance/reqsig "LTE intent resource"), rebuilt from
// the payload and this device's own identity, never taken from the signer.
func lteResource(org, device, intentID string, id *postboxIdentity) (string, error) {
	if org != id.tenant || device != id.uri || !lteUUID.MatchString(intentID) || !lteUUID.MatchString(id.uuid) || !lteUUID.MatchString(org) {
		return "", fmt.Errorf("LTE statement for %q in %q (intent %q) is not this device", device, org, intentID)
	}
	return registrycrypto.LTEResource(org, id.uuid, intentID), nil
}

// lteReaders checks an intent's readers as the device's bounds (lte.proto).
// A reader is an operator of the device's own tenant, by its canonical
// principal only: "spiffe://wendy.sh/tenant/<tenant>/operator/<sub>", as
// Cloud accepts it; no service/user- alias, no other tenant.
func lteReaders(tenant string, readers []*cloudpbv2.LteReader) error {
	if len(readers) < 1 || len(readers) > 32 {
		return fmt.Errorf("%d readers, not 1..32", len(readers))
	}
	seen := map[string]bool{}
	for _, r := range readers {
		prefix := "spiffe://wendy.sh/tenant/" + tenant + "/operator/"
		sub, isOperator := strings.CutPrefix(r.GetPrincipal(), prefix)
		p, err := certs.ParsePrincipal(r.GetPrincipal())
		sum := sha256.Sum256(r.GetPublicKey())
		switch {
		case !isOperator || sub == "" || strings.ContainsAny(sub, "/?#") || err != nil || p.EntityType != certs.EntityUser || p.TenantUUID != tenant:
			return fmt.Errorf("reader %q is not an operator of tenant %s", r.GetPrincipal(), tenant)
		case len(r.GetPublicKey()) != 1216 || hex.EncodeToString(sum[:]) != r.GetRecipientKeyId():
			return fmt.Errorf("reader key %q does not match its public key", r.GetRecipientKeyId())
		case seen[r.GetRecipientKeyId()]:
			return fmt.Errorf("reader key %q listed twice", r.GetRecipientKeyId())
		}
		seen[r.GetRecipientKeyId()] = true
	}
	return nil
}

func (p *Postbox) applyLTEIntent(id *postboxIdentity, r *cloudpbv2.LteModemIntent) (cloudpbv2.ApplyOutcome, string, error) {
	s := p.lte.Store()
	if s == nil || s.Principal() != id.uri {
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED, "lte_store", errors.New("LTE store unavailable")
	}
	unwrap := func(err error) (cloudpbv2.ApplyOutcome, string, error) {
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_UNWRAP, "unwrap", err
	}
	if err := lteReaders(id.tenant, r.GetReaders()); err != nil {
		return unwrap(err)
	}
	if r.GetFactoryPassword() != nil || r.GetFactoryWrap() != nil {
		return unwrap(errors.New("LTE factory password must come from the app assignment"))
	}
	readers, err := proto.Marshal(&cloudpbv2.LteModemIntent{Readers: r.GetReaders()})
	if err != nil {
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED, "apply", err
	}
	dup, err := s.ApplyIntent(r.GetIntentId(), r.GetRevision(), r.GetFactorySecret(), r.GetSecretWrite(), readers, r.GetReplaceModem())
	switch {
	case dup:
		// Consumed without effect; the wire has no duplicate outcome.
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLIED, "", nil
	case errors.Is(err, ErrLTEStale):
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_STALE, "stale", err
	case errors.Is(err, ErrLTETarget):
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_REJECTED_TARGET, "target", err
	case errors.Is(err, ErrLTEUnwrap):
		return unwrap(err)
	case err != nil:
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED, "apply", err
	}
	return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLIED, "", nil
}

func (p *Postbox) applyLTERemoval(id *postboxIdentity, r *cloudpbv2.LteModemRemoval) (cloudpbv2.ApplyOutcome, string, error) {
	s := p.lte.Store()
	if s == nil || s.Principal() != id.uri {
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED, "lte_store", errors.New("LTE store unavailable")
	}
	if err := s.Remove(r.GetIntentId()); err != nil {
		return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLY_FAILED, "apply", err
	}
	return cloudpbv2.ApplyOutcome_APPLY_OUTCOME_APPLIED, "", nil
}
