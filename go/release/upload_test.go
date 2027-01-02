package release_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"github.com/wendylabsinc/wendy/go/release"
)

type registry struct {
	cloudpb.ArtifactRegistryServiceClient
}

func TestPublishRefusesUnknownBlobBeforeGrant(t *testing.T) {
	dir := t.TempDir()
	p := release.Publisher{
		Registry: &registry{},
		PublishManifest: func(ctx context.Context, req *cloudpb.PublishArtifactRequest) (*cloudpb.PublishArtifactResponse, error) {
			if req.GetOrganizationId() != "org" || req.GetAppReleaseId() != "id" || len(req.GetManifest().GetBlobs()) == 0 {
				t.Fatal("missing artifact metadata")
			}
			return &cloudpb.PublishArtifactResponse{MissingCiphertextDigests: []string{"unknown"}}, nil
		},
		Grant: func(context.Context, string, []byte, []*cloudpb.RecipientKey) error {
			t.Fatal("granted before confirming upload")
			return nil
		},
	}
	if _, err := p.Publish(t.Context(), "org", "id", empty.Image, dir); err == nil || !strings.Contains(err.Error(), "not in this artifact") {
		t.Fatalf("unexpected publish result %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("scratch files not cleaned up: %v %v", entries, err)
	}
}
