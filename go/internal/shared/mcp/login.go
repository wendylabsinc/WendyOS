package mcp

import (
	"context"
	"runtime"
	"sync"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/accountops"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// oidcLoginSession is one wendy-auth browser sign-in: a loopback listener
// waiting for the authorization redirect, then the token exchange, operator
// certificate and the config save.
type oidcLoginSession struct {
	url       string
	expiresAt time.Time

	done chan struct{} // closed when the session ends, signed in or not

	mu  sync.Mutex
	err error
}

// URL is the sign-in link for a browser on this machine.
func (l *oidcLoginSession) URL() string { return l.url }

// ExpiresAt is when the session stops waiting for the browser.
func (l *oidcLoginSession) ExpiresAt() time.Time { return l.expiresAt }

// Done is closed when the session ends, signed in or not.
func (l *oidcLoginSession) Done() <-chan struct{} { return l.done }

// Err is why the session failed; nil while it runs and after success.
func (l *oidcLoginSession) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *oidcLoginSession) finish(err error) {
	l.mu.Lock()
	l.err = err
	l.mu.Unlock()
	close(l.done)
}

// StartLogin starts the same production sign-in as wendy auth login, without
// writing to the MCP protocol stream. It returns the link while the browser
// redirect, certificate issuance and session save continue in the background.
// Cancelling ctx ends the wait for the browser.
func StartLogin(ctx context.Context) (LoginSession, error) {
	session := &oidcLoginSession{done: make(chan struct{})}
	urls := make(chan string, 1)
	go func() {
		session.finish(browserlogin.Run(ctx, browserlogin.Defaults(false), browserlogin.Hooks{
			Authorize: func(authURL string) { urls <- authURL },
			Saving:    func(cfg *config.Config, added config.AuthConfig) { adoptLogin(runtime.GOOS, cfg, added) },
		}))
	}()
	select {
	case session.url = <-urls:
	case <-session.done:
		select {
		case session.url = <-urls: // it ended just after its URL existed
		default:
			// It ended before a browser was needed: invalid options, a
			// refused realm, or the callback port in use.
			return nil, session.Err()
		}
	}
	session.expiresAt = time.Now().Add(browserlogin.Timeout)
	return session, nil
}

// Mobile apps follow the new sign-in. Desktop hosts share the CLI profile:
// recover from AUTH_REQUIRED without replacing a usable current account.
func adoptLogin(platform string, cfg *config.Config, added config.AuthConfig) {
	if platform != "ios" && platform != "android" {
		current, err := config.ResolveAuth(cfg, "", nil)
		if err == nil && len(current.Certificates) > 0 && !accountops.CertExpired(current.Certificates[0], time.Now()) {
			return
		}
	}
	browserlogin.SelectLogin(cfg, added)
}

// RenewConnectionLogin renews the expired login used by the MCP certificate
// watch before it reconnects. It does not change the active account.
func RenewConnectionLogin(ctx context.Context, cert config.CertificateInfo) error {
	return cloudaccess.RenewConnectionLogin(ctx, cert, func(ctx context.Context, auth *config.AuthConfig) error {
		return browserlogin.RefreshOperator(ctx, auth, nil)
	})
}
