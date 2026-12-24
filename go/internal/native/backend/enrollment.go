package backend

import (
	"errors"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

func (b *Backend) DeviceEnrollment(session uint64) (*enrollment.Status, error) {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return nil, errors.New("select a device first")
	}
	if err := b.validSession(session); err != nil {
		return nil, err
	}
	if b.lite != nil {
		client, ok := b.lite.(interface {
			EnrollmentChallenge(bool) (*litepb.WendyComEnrollmentChallenge, error)
		})
		if !ok {
			return nil, errors.New("this device cannot report enrollment status")
		}
		state, err := client.EnrollmentChallenge(true)
		if err != nil {
			return nil, err
		}
		if state == nil {
			return nil, errors.New("the device did not report enrollment status")
		}
		if !state.Enrolled && (state.GetDeviceId() != "" || state.GetTenantId() != "") {
			return nil, errors.New("this device has a pending enrollment; allow it to finish before checking again")
		}
		return &enrollment.Status{Enrolled: state.Enrolled, OrganizationID: state.GetTenantId(), DeviceID: state.GetDeviceId()}, nil
	}
	conn, err := b.connection(session)
	if err != nil {
		return nil, err
	}
	return enrollment.Read(ctx, conn.Conn, enrollmentDirectory().DeviceOrganizationName)
}

func (b *Backend) EnrollmentOrganizations() ([]accountops.EnrollmentOrganization, error) {
	ctx, done := b.begin()
	defer done()
	return enrollmentDirectory().EnrollmentOrganizations(ctx)
}

func (b *Backend) EnrollDevice(session uint64, account, organization, name string) error {
	ctx, done := b.begin()
	defer done()
	if session == 0 {
		return errors.New("select a device first")
	}
	conn, err := b.connection(session)
	if err != nil {
		return err
	}
	next, err := enrollflow.EnrollOnline(ctx, conn, account, organization, name, cloudaccess.EnsureFreshCertificate, savedAccounts().Refresh, enrollmentDirectory().DeviceOrganizationName)
	if err != nil {
		return err
	}
	if next != conn {
		b.replaceEnrolledConnection(next)
	}
	return nil
}

// Enrollment may upgrade the selected connection to mTLS without changing its
// device session. Publish the replacement before closing the previous transport.
// The caller holds b.mu.
func (b *Backend) replaceEnrolledConnection(next *grpcclient.AgentConnection) {
	previous := b.conn
	b.conn = next
	b.publishDeviceRPCSession()
	previous.Close()
}

func enrollmentDirectory() accountops.Directory {
	svc := savedAccounts()
	return accountops.Directory{Refresh: svc.Refresh, Fresh: cloudaccess.OAuthAccessTokenFreshFor, Legacy: svc.LegacyOrganizations}
}
