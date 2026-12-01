package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	pb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
)

// The site-only lease uses the existing atomic fleet receipt and public Site
// APIs. No device tags or site memberships are written by this fixture.
func selectionFixture(ctx context.Context, c grpc.ClientConnInterface, a *config.AuthConfig, o options) (any, error) {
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
