package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// The site-only lease uses the existing atomic fleet receipt and public Site
// APIs. No device tags or site memberships are written by this fixture.
func selectionFixture(ctx context.Context, c grpc.ClientConnInterface, a *config.AuthConfig, o options) (any, error) {
	if o.operation == "selection-state-raw" {
		return selectionEvidence(ctx, c, o)
	}
	if o.operation == "selection-state" {
		ds, err := deployments(ctx, c, o)
		if err != nil {
			return nil, err
		}
		rows, err := pages(func(token string) ([]*pb.AppDeviceState, string, error) {
			r, e := pb.NewDeploymentServiceClient(c).ListAppDeviceStates(ctx, &pb.ListAppDeviceStatesRequest{OrganizationId: o.tenant, AppId: o.app, PageSize: 2, PageToken: token})
			return r.GetRows(), r.GetNextPageToken(), e
		})
		return map[string]any{"deploymentCount": len(ds), "assignmentCount": len(rows)}, err
	}
	sites, err := pb.NewSiteServiceClient(c).ListSites(ctx, &pb.ListSitesRequest{OrganizationId: o.tenant})
	if err != nil {
		return nil, err
	}
	var lease fleetLease
	if o.operation == "empty-site-prepare" {
		for _, site := range sites.Sites {
			if site.Name == o.app {
				return nil, errors.New("owned empty-site name must be initially absent")
			}
		}
		guard, err := os.OpenFile("fleet-lease.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, err
		}
		if err = guard.Close(); err != nil {
			return nil, err
		}
		lease.App = o.app
		if err = saveLease(lease); err != nil {
			return nil, err
		}
		site := new(pb.Site)
		if err = cloudrequest.Invoke(ctx, c, a, pb.SiteService_CreateSite_FullMethodName, &pb.CreateSiteRequest{OrganizationId: o.tenant, Name: o.app, Description: "Owned E2E empty site"}, site); err != nil {
			return nil, err
		}
		lease.Site = site.Id
		if err = saveLease(lease); err != nil {
			return nil, err
		}
		observed, err := pb.NewSiteServiceClient(c).ListSites(ctx, &pb.ListSitesRequest{OrganizationId: o.tenant})
		if err != nil {
			return nil, err
		}
		for _, current := range observed.Sites {
			if current.Id == site.Id && current.Name == o.app && current.OrganizationId == o.tenant && current.Description == "Owned E2E empty site" && current.DeviceCount == 0 {
				return map[string]any{"id": current.Id, "name": current.Name}, nil
			}
		}
		return nil, errors.New("created owned site was not observed empty")
	}
	data, err := os.ReadFile("fleet-lease.json")
	if os.IsNotExist(err) {
		return map[string]any{"removed": true}, nil
	}
	if err != nil || json.Unmarshal(data, &lease) != nil || lease.App != o.app || len(lease.Assets) != 0 {
		return nil, errors.New("exact owned site-only lease required")
	}
	for _, site := range sites.Sites {
		// A prepare error may precede the create receipt. Only the predeclared
		// unique name/description may reconcile that partial owned creation.
		if site.Id != lease.Site && (lease.Site != "" || site.Name != o.app) {
			continue
		}
		if site.OrganizationId != o.tenant || site.Name != o.app || site.Description != "Owned E2E empty site" || site.DeviceCount != 0 {
			return nil, errors.New("owned site changed or gained members; retain its lease")
		}
		if err = cloudrequest.Invoke(ctx, c, a, pb.SiteService_DeleteSite_FullMethodName, &pb.DeleteSiteRequest{OrganizationId: o.tenant, SiteId: site.Id}, new(pb.DeleteSiteResponse)); err != nil {
			return nil, err
		}
	}
	remaining, err := pb.NewSiteServiceClient(c).ListSites(ctx, &pb.ListSitesRequest{OrganizationId: o.tenant})
	if err != nil {
		return nil, err
	}
	for _, site := range remaining.Sites {
		if site.Id == lease.Site || site.Name == o.app {
			return nil, errors.New("owned site remains; retain its lease")
		}
	}
	if err = os.Remove("fleet-lease.json"); err != nil {
		return nil, err
	}
	return map[string]any{"removed": true}, nil
}

// Only nonsecret row identities and paging metadata cross this boundary. Swift
// validates completeness/scope and derives acceptance counts; legacy callers of
// selection-state retain their original projection above.
type selectionDeploymentRow struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organizationId"`
	AppID          string `json:"appId"`
}
type selectionFrame struct {
	Total       int32                    `json:"total"`
	Deployments []selectionDeploymentRow `json:"deployments"`
}
type selectionDeploymentPage struct {
	Offset         int32            `json:"offset"`
	Limit          int32            `json:"limit"`
	IncludeRemoved bool             `json:"includeRemoved"`
	Frames         []selectionFrame `json:"frames"`
}
type selectionDeviceRow struct {
	AssetID string `json:"assetId"`
	AppID   string `json:"appId"`
}
type selectionDevicePage struct {
	PageToken     string               `json:"pageToken"`
	NextPageToken string               `json:"nextPageToken"`
	Rows          []selectionDeviceRow `json:"rows"`
}

func selectionEvidence(ctx context.Context, c grpc.ClientConnInterface, o options) (any, error) {
	client := pb.NewDeploymentServiceClient(c)
	deploymentPages := make([]selectionDeploymentPage, 0)
	for offset := int32(0); ; {
		request := &pb.ListDeploymentsRequest{OrganizationId: o.tenant, AppId: o.app, Offset: offset, Limit: 2, IncludeRemoved: true}
		stream, err := client.ListDeployments(ctx, request)
		if err != nil {
			return nil, err
		}
		page := selectionDeploymentPage{Offset: request.Offset, Limit: request.Limit, IncludeRemoved: request.IncludeRemoved, Frames: make([]selectionFrame, 0)}
		var count, total int32
		for {
			response, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			frame := selectionFrame{Total: response.Total, Deployments: make([]selectionDeploymentRow, 0, len(response.Deployments))}
			for _, row := range response.Deployments {
				frame.Deployments = append(frame.Deployments, selectionDeploymentRow{ID: row.GetId(), OrganizationID: row.GetOrganizationId(), AppID: row.GetAppId()})
			}
			page.Frames = append(page.Frames, frame)
			count += int32(len(response.Deployments))
			total = response.Total
		}
		deploymentPages = append(deploymentPages, page)
		offset += count
		// Preserve an empty page as evidence: Swift rejects it if an advertised
		// total remains outstanding instead of treating it as proven absence.
		if count == 0 || offset >= total {
			break
		}
	}
	devicePages := make([]selectionDevicePage, 0)
	_, err := pages(func(token string) ([]*pb.AppDeviceState, string, error) {
		response, err := client.ListAppDeviceStates(ctx, &pb.ListAppDeviceStatesRequest{OrganizationId: o.tenant, AppId: o.app, PageSize: 2, PageToken: token})
		if err != nil {
			return nil, "", err
		}
		page := selectionDevicePage{PageToken: token, NextPageToken: response.NextPageToken, Rows: make([]selectionDeviceRow, 0, len(response.Rows))}
		for _, row := range response.Rows {
			page.Rows = append(page.Rows, selectionDeviceRow{AssetID: row.GetAssetId(), AppID: row.GetState().GetAppId()})
		}
		devicePages = append(devicePages, page)
		return response.Rows, response.NextPageToken, nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"organizationId": o.tenant, "appId": o.app, "deploymentPages": deploymentPages, "devicePages": devicePages}, nil
}
