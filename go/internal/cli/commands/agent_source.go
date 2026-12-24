package commands

import (
	"context"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentupgrade"
)

func agentResolver() agentupgrade.Resolver {
	return agentupgrade.Resolver{GitHubToken: os.Getenv("GITHUB_TOKEN"), DownloadPolicy: imageDownloadPolicy}
}

func resolveAgentArtifact(ctx context.Context, osName, arch string, nightly bool) ([]byte, string, string, error) {
	return agentResolver().ResolveArtifact(ctx, osName, arch, nightly)
}

func resolveAgentVersion(nightly bool) (string, string, error) {
	return agentResolver().ResolveVersion(context.Background(), nightly)
}
