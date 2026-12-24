package enrollflow

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/wendylabsinc/wendy/go/enrollment"
	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudenroll"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudsession"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/devicename"
	"github.com/wendylabsinc/wendy/go/internal/shared/failure"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
	"github.com/wendylabsinc/wendy/go/internal/shared/pintarget"
)

func DefaultName(host string) string {
	h := strings.TrimSpace(host)
	if h == "" || net.ParseIP(h) != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(h, ".local"))
}

// EnrollOnline returns the verified connection for subsequent device operations.
// The caller must replace and close the original connection when it differs.
func EnrollOnline(ctx context.Context, conn *grpcclient.AgentConnection, account, organization, name string, renew, refresh cloudsession.RefreshAccessToken, orgName func(context.Context, string, string) string) (*grpcclient.AgentConnection, error) {
	if account == "" || organization == "" {
		return nil, errors.New("choose an organization before enrolling")
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	auth, ok := cfg.ContextByName(account)
	if !ok || len(auth.Certificates) == 0 || auth.OrganizationKey() != organization {
		return nil, failure.Wrap(errors.New("this organization account is no longer available; sign in and choose it again"), failure.AuthenticationRequired, failure.SignIn)
	}
	if err := renew(ctx, auth); err != nil {
		return nil, fmt.Errorf("sign in to this organization again: %w", err)
	}
	if err := ValidateCertificate(auth, time.Now(), cloudaccess.ErrCertExpired); err != nil {
		return nil, err
	}
	if conn == nil || conn.Conn == nil {
		return nil, errors.New("device provisioning service is unavailable")
	}
	current, err := enrollment.Read(ctx, conn.Conn, orgName)
	if err != nil {
		return nil, fmt.Errorf("check device enrollment before trying again: %w", err)
	}
	if current.Enrolled {
		return nil, errors.New("this device is already enrolled")
	}

	if err := cloudenroll.RequireClosedDeviceOwner(ctx, conn.Conn); err != nil {
		return nil, err
	}
	var identity *certs.WendyIdentity
	if auth.OAuthIssuer != "" {
		acme, err := PrepareACME(ctx, conn, auth, "")
		if err != nil {
			return nil, err
		}
		if err := cloudenroll.CheckDeviceInternet(ctx, conn.Conn, acme.DirectoryURL); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, err = onlineName(ctx, conn.Host, name, auth, refresh)
		if err != nil {
			return nil, err
		}
		identity, name, err = Provision(ctx, ctx, conn, auth, name, acme, refresh, ProvisionOptions{})
		if err != nil {
			return nil, err
		}
	} else {
		name, err = onlineName(ctx, conn.Host, name, auth, refresh)
		if err != nil {
			return nil, err
		}
		identity, name, err = Legacy(ctx, conn, auth, name, 0, refresh, nil)
		if err != nil {
			return nil, err
		}
	}
	binding := Binding{Pins: pintarget.OpenPinStore, Local: pintarget.OpenLocalPinStore, AddressKey: pintarget.PinKeyForAddr}
	return binding.VerifyAndSave(ctx, conn, auth, identity, name)
}

func onlineName(ctx context.Context, host, name string, auth *config.AuthConfig, refresh cloudsession.RefreshAccessToken) (string, error) {
	if name == "" {
		name = DefaultName(host)
		if name == "" {
			return "", errors.New("device name is required")
		}
		if auth.OAuthIssuer != "" {
			lookup, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			// This preflight is advisory. Cloud checks again during the reservation.
			assets, _ := (accountops.Services{Refresh: refresh}).Assets(lookup, auth, false)
			for _, asset := range assets {
				if strings.EqualFold(asset.GetName(), name) {
					return "", fmt.Errorf("device name %q is already in use", name)
				}
			}
		}
	}
	if err := devicename.ValidateHostname(name); err != nil {
		return "", fmt.Errorf("device name %q is not usable: %w", name, err)
	}
	return name, nil
}
