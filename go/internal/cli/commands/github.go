package commands

import (
	"context"
	"net/http"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/shared/githubapi"
)

func newGitHubAPIGetRequest(rawURL string) (*http.Request, error) {
	return githubapi.NewGetRequest(context.Background(), rawURL, os.Getenv("GITHUB_TOKEN"))
}
