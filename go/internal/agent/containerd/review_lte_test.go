package containerd

import (
	"context"
	"errors"
	containerd "github.com/containerd/containerd/v2/client"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	localoci "github.com/wendylabsinc/wendy/go/internal/agent/oci"
	"github.com/wendylabsinc/wendy/go/internal/shared/appconfig"
	"go.uber.org/zap"
	"testing"
)

type reviewImage struct {
	containerd.Image
	digest string
	fail   bool
}

func (r reviewImage) Target() ocispec.Descriptor {
	return ocispec.Descriptor{Digest: digest.Digest(r.digest)}
}
func (r reviewImage) Spec(context.Context) (ocispec.Image, error) {
	if r.fail {
		return ocispec.Image{}, errors.New("unavailable")
	}
	return ocispec.Image{Config: ocispec.ImageConfig{Entrypoint: []string{"/bin/lte"}}}, nil
}
func TestReviewLTERecreate(t *testing.T) {
	for _, kind := range []string{"orphan", "secondary"} {
		for _, mode := range []string{"original", "changed", "unavailable", "override", "untrusted"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				labels := wendyLabels(lteApp, "", "1", nil, []appconfig.Entitlement{{Type: "lte-modem"}}, "", nil)
				addReleaseIdentity(labels, lteSigned, nil)
				image := reviewImage{digest: lteSigned, fail: mode == "unavailable"}
				if mode == "changed" {
					image.digest = lteUnsigned
				}
				v := &syntheticLTEVerifier{signed: map[string]string{lteSigned: "wendy-lte-service"}}
				if mode == "untrusted" {
					delete(v.signed, lteSigned)
				}
				g := &grantRecorder{}
				c := &Client{logger: zap.NewNop(), lteAppVerifier: v, systemAPISocketProvider: g}
				args := []string{"/bin/lte"}
				if mode == "override" {
					args = []string{"/bin/other"}
				}
				launch := launchOfSpec(&specs.Spec{Process: &specs.Process{Args: args, Cwd: "/"}}, labels)
				if kind == "secondary" {
					launch = launchOfLocalSpec(&localoci.Spec{Process: &localoci.Process{Args: args, Cwd: "/"}}, labels)
				}
				got := c.recreatedLTELabels(context.Background(), labels, image, launch)
				if mode == "original" {
					if got[labelKeyLTEWithheld] != "" || len(g.calls) != 0 || len(v.calls) != 1 {
						t.Fatal("lost original grant or missing verification")
					}
				} else {
					if got[labelKeyLTEWithheld] != "true" || len(g.calls) != 1 || g.calls[0] != "release "+lteApp+"/" {
						t.Fatal("failed to withhold", g.calls)
					}
					if _, err := c.restoredLTELaunch(context.Background(), nil, got); err == nil {
						t.Fatal("failed to persist denial")
					}
				}
			})
		}
	}
}
