package commands

import (
	"context"

	"github.com/wendylabsinc/wendy/go/internal/shared/agentdial"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/enrollflow"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

type enrollmentBindingRecorderKey struct{}

func enrollmentBinding() enrollflow.Binding {
	return enrollflow.Binding{Pins: agentdial.OpenPinStore, Local: cliDial.OpenLocalPinStore, AddressKey: cliDial.PinKeyForAddr}
}

func verifyAndSaveEnrollment(ctx context.Context, prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) (*grpcclient.AgentConnection, error) {
	b := enrollmentBinding()
	b.DeferSave, _ = ctx.Value(enrollmentBindingRecorderKey{}).(func(func() error))
	return b.VerifyAndSave(ctx, prior, auth, identity, name)
}

func saveEnrollmentBinding(prior *grpcclient.AgentConnection, auth *config.AuthConfig, identity *certs.WendyIdentity, name string) error {
	return enrollmentBinding().SaveBinding(prior, auth, identity, name)
}
