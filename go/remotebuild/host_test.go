package remotebuild_test

import (
	"testing"

	pb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb/v2"
	"github.com/wendylabsinc/wendy/go/remotebuild"
)

func TestHostSelectionAndEligibility(t *testing.T) {
	host, err := remotebuild.SelectHost(" worker ", func() (string, error) { t.Fatal("unneeded default"); return "", nil })
	if err != nil || host != "worker" {
		t.Fatal(host, err)
	}
	caps := &pb.GetBuildCapabilitiesResponse{BuilderEnabled: true, BuildkitAvailable: true, NativePlatforms: []string{"linux/arm64"}, EmulatedPlatforms: []string{"linux/amd64"}}
	if err := remotebuild.CheckHost(host, caps, "linux/arm64", nil); err != nil {
		t.Fatal(err)
	}
	var notices []string
	if err := remotebuild.CheckHost(host, caps, "linux/amd64", func(s string) { notices = append(notices, s) }); err != nil || len(notices) != 1 {
		t.Fatal(notices, err)
	}
	if err := remotebuild.CheckHost(host, caps, "unknown", nil); err == nil {
		t.Fatal("allowed unsupported platform")
	}
}
