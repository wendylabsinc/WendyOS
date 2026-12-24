// Package appstore resolves Wendy AppStore listings and installs their images
// through a caller-owned agent connection.
package appstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/containerops"
	"github.com/wendylabsinc/wendy/go/deploy"
	"github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// Image is the JSON returned by GET /v1/apps/{app_id}/image.
type Image struct {
	AppID      string `json:"app_id"`
	Source     string `json:"source"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Reference  string `json:"reference"`
}

// Resolve asks the AppStore API for the OCI image reference of an app ID.
func Resolve(ctx context.Context, base, appID string) (Image, error) {
	base = strings.TrimRight(base, "/")
	endpoint := fmt.Sprintf("%s/v1/apps/%s/image", base, url.PathEscape(appID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Image{}, err
	}
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return Image{}, fmt.Errorf("contacting the AppStore: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return Image{}, fmt.Errorf("app %q is not in the AppStore", appID)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return Image{}, fmt.Errorf("AppStore returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var out Image
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Image{}, fmt.Errorf("parsing AppStore response: %w", err)
	}
	if strings.TrimSpace(out.Reference) == "" {
		return Image{}, fmt.Errorf("AppStore returned no image reference for %q", appID)
	}
	return out, nil
}

// InstallOptions controls whether an installed app starts immediately.
type InstallOptions struct {
	NoStart bool
	// Create optionally supplies an interactive progress implementation.
	// It must wait for the agent to finish creation. The default is deploy.Create.
	Create func(context.Context, agentpb.WendyContainerServiceClient, *agentpb.CreateContainerRequest) error
}

// Install uses the requested app ID as the container name, independent of the
// store's optional metadata. A start failure leaves the container in place.
func Install(ctx context.Context, service agentpb.WendyContainerServiceClient, appID string, image Image, opts InstallOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if service == nil || strings.TrimSpace(appID) == "" || strings.TrimSpace(image.Reference) == "" {
		return errors.New("a container service, app ID and image reference are required")
	}
	req := &agentpb.CreateContainerRequest{
		ImageName:     image.Reference,
		AppName:       appID,
		RestartPolicy: &agentpb.RestartPolicy{Mode: agentpb.RestartPolicyMode_UNLESS_STOPPED},
	}
	var err error
	if opts.Create != nil {
		err = opts.Create(ctx, service, req)
	} else {
		_, err = deploy.Create(ctx, service, req, deploy.Creation{})
	}
	if err != nil {
		return fmt.Errorf("installing %s: %w", appID, err)
	}
	if opts.NoStart {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Started is the agent's acknowledgement. Drop the output subscription
	// immediately afterwards, even when the caller keeps its connection open.
	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := containerops.Start(startCtx, service, appID); err != nil {
		return fmt.Errorf("starting %s: %w", appID, err)
	}
	return nil
}
