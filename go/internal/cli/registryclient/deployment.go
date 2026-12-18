package registryclient

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

// PreparedDeployment holds the verified recipients and the release key in the
// worker between checking the release and receiving Cloud's new deployment ID.
type PreparedDeployment struct {
	client   *Client
	manifest *cloudpb.ArtifactManifest
	content  []byte
	devices  []string
	verified map[string][]byte
}

var ErrDeviceKey = errors.New("could not verify a selected device's registry key")

// CanonicalID accepts only nonzero UUIDs in the spelling used for signed resources.
func CanonicalID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil && parsed.String() == id
}

func (op *Client) PrepareDeployment(ctx context.Context, releaseID, digest string, devices []string, keys []*cloudpb.RecipientKey) (*PreparedDeployment, error) {
	if !CanonicalID(releaseID) || digest == "" || len(devices) == 0 || len(devices) > 1000 {
		return nil, errors.New("a release, digest and specific devices are required")
	}
	pub := make(map[string][]byte, len(devices))
	for _, uri := range devices {
		id, err := certs.ParsePrincipal(uri)
		if err != nil || id.EntityType != certs.EntityAsset || !CanonicalID(id.EntityID) ||
			uri != certs.DeviceSPIFFEURI(op.org, id.EntityID) || pub[uri] != nil {
			return nil, ErrDeviceKey
		}
		key, err := op.Verified(keys, uri)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrDeviceKey, err)
		}
		pub[uri] = key
	}
	m, key, err := op.OpenRelease(ctx, releaseID, digest)
	if err != nil {
		return nil, err
	}
	return &PreparedDeployment{client: op, manifest: m, content: key, devices: slices.Clone(devices), verified: pub}, nil
}

func (p *PreparedDeployment) Clear() {
	clear(p.content)
	p.content = nil
}

// DeviceWraps returns only the encrypted keys carried by the signed device
// statements. On retry, use the same deployment key as the first devices.
func (p *PreparedDeployment) DeviceWraps(ctx context.Context, id string, resume bool) ([]*cloudpb.KeyWrap, error) {
	defer p.Clear()
	if !CanonicalID(id) || p.content == nil {
		return nil, errors.New("invalid or expired deployment")
	}
	var key []byte
	var err error
	if resume {
		key, _, err = p.client.ExistingDeploymentKey(ctx, id, p.manifest, false)
		if err != nil {
			return nil, err
		}
	}
	if key == nil {
		key, _, err = p.client.NewDeploymentKey(ctx, id, p.manifest, p.content)
		if err != nil {
			return nil, err
		}
	}
	defer clear(key)
	keyID := registrycrypto.KeyID(key)
	wraps := make([]*cloudpb.KeyWrap, 0, len(p.devices))
	for _, uri := range p.devices {
		w, err := p.client.Wrap(registrycrypto.ScopeDeployment, id, keyID, key, cloudpb.RecipientKind_RECIPIENT_KIND_DEVICE, uri, p.verified[uri])
		if err != nil {
			return nil, err
		}
		wraps = append(wraps, w)
	}
	return wraps, nil
}
