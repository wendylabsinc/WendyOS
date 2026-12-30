package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// Recipients separates verified public keys and individual failures by device URI.
type Recipients struct {
	Verified map[string][]byte
	Blocked  map[string]error
}

func (r Recipients) Problems() error {
	var errs []error
	for _, uri := range slices.Sorted(maps.Keys(r.Blocked)) {
		errs = append(errs, r.Blocked[uri])
	}
	return errors.Join(errs...)
}

// Lookup resolves the requested device IDs using caller-owned trust policy.
type Lookup func(context.Context, []string) (Recipients, error)

// Scope results to the exact reviewed device IDs, even if the caller has a
// broader directory cached. Never silently drop an unresolved device.
func (op Client) recipients(ctx context.Context, ids []string, lookup Lookup) (Recipients, error) {
	if lookup == nil {
		return Recipients{}, errors.New("missing recipient lookup")
	}
	keys, err := lookup(ctx, ids)
	if err != nil {
		return Recipients{}, err
	}
	out := Recipients{Verified: map[string][]byte{}, Blocked: map[string]error{}}
	for uri := range op.uris(ids) {
		if err := keys.Blocked[uri]; err != nil {
			out.Blocked[uri] = err
		} else if key := keys.Verified[uri]; len(key) > 0 {
			out.Verified[uri] = key
		} else {
			out.Blocked[uri] = fmt.Errorf("%s: missing verified device key", uri)
		}
	}
	return out, nil
}

// RecipientKeyBatch keeps the directory response below the default 4 MiB
// gRPC receive limit even with 50 KiB registrations and certificate chains.
const RecipientKeyBatch = 64

// LookupRecipients fails the entire lookup on a directory error. A missing
// or invalid registration blocks only the affected device.
func (op Client) LookupRecipients(ctx context.Context, dir pb.KeyDirectoryServiceClient, ids []string, verify func(id, principal string, keys []*pb.RecipientKey) ([]byte, error)) (Recipients, error) {
	if dir == nil || verify == nil || op.OrganizationID == "" {
		return Recipients{}, errors.New("missing directory, organization or verification policy")
	}
	principals := make([]string, len(ids))
	for i, id := range ids {
		principals[i] = certs.DeviceSPIFFEURI(op.OrganizationID, id)
	}
	var served []*pb.RecipientKey
	for batch := range slices.Chunk(principals, RecipientKeyBatch) {
		if err := ctx.Err(); err != nil {
			return Recipients{}, err
		}
		resp, err := dir.GetRecipientKeys(ctx, &pb.GetRecipientKeysRequest{OrganizationId: op.OrganizationID, Principals: batch})
		if err != nil {
			return Recipients{}, fmt.Errorf("fetching device keys: %w", err)
		}
		served = append(served, resp.GetKeys()...)
	}
	out := Recipients{Verified: map[string][]byte{}, Blocked: map[string]error{}}
	for i, uri := range principals {
		if err := ctx.Err(); err != nil {
			return Recipients{}, err
		}
		pub, err := verify(ids[i], uri, served)
		if err != nil {
			out.Blocked[uri] = err
		} else if len(pub) == 0 {
			out.Blocked[uri] = fmt.Errorf("%s: missing verified device key", uri)
		} else {
			out.Verified[uri] = pub
		}
	}
	return out, nil
}

// ReviewMoves asks for consent for each added device that holds a different
// deployment of the same app. Any refusal discards the entire move set.
func (op Client) ReviewMoves(ctx context.Context, appID, deploymentID string, added []string, confirm func(id, from string) error) (map[string]string, error) {
	moves := map[string]string{}
	if len(added) == 0 {
		return moves, nil
	}
	if confirm == nil {
		return nil, errors.New("missing move review")
	}
	states, err := op.DeviceStates(ctx, appID, "")
	if err != nil {
		return nil, err
	}
	for _, id := range added {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		held := OtherDeployment(states, id, appID)
		if held == nil || held.GetDeploymentId() == deploymentID {
			continue
		}
		if err := confirm(id, held.GetDeploymentId()); err != nil {
			return nil, err
		}
		moves[id] = held.GetDeploymentId()
	}
	return moves, nil
}
