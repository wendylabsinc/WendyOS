package commands

import (
	"context"
	"errors"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type DesktopEnrollment = enrollment.Status

type DesktopEnrollmentOrganization = accountops.EnrollmentOrganization

func DesktopDeviceEnrollment(ctx context.Context, conn *grpcclient.AgentConnection) (*DesktopEnrollment, error) {
	if conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	return enrollment.Read(ctx, conn.Conn, deviceOrganizationName)
}

func DesktopEnrollmentOrganizations(ctx context.Context) ([]DesktopEnrollmentOrganization, error) {
	return organizationDirectory().EnrollmentOrganizations(ctx)
}

// DesktopEnrollDevice returns the verified connection for subsequent device operations.
// The caller must replace and close the original connection when it differs.
func DesktopEnrollDevice(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, name string) (*grpcclient.AgentConnection, error) {
	return enrollflow.EnrollOnline(ctx, conn, account, organization, name, ensureFreshCertificateFn, cloudaccess.EnsureCloudAccessToken, deviceOrganizationName)
}
