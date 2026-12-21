//go:build linux

package containerd

import (
	"testing"

	digest "github.com/opencontainers/go-digest"
)

// TestIntegrationAssembleImageKeepsDockerConfigFields is WDY-4447 as it was
// observed on a device: read back from a live containerd's content store. See
// unpack_integration_test.go for how to run it.
func TestIntegrationAssembleImageKeepsDockerConfigFields(t *testing.T) {
	c, ctx := newIntegrationClient(t)
	img := newIntegrationImage(t, c, ctx)
	img.config = []byte(healthcheckImageConfig)

	image := assembleIntegrationImage(t, c, ctx, img)

	var diffIDs []digest.Digest
	for _, h := range img.headers {
		diffIDs = append(diffIDs, digest.Digest(h.DiffId))
	}
	requireHealthcheckImageConfig(t, ctx, c.client.ContentStore(), image.Target(), diffIDs)
}
