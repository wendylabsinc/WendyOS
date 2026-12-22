package commands

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/tui"
	"github.com/wendylabsinc/wendy/go/internal/shared/browserlogin"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/timeproof"
)

// performOIDCLogin owns terminal presentation. Native apps and MCP never
// receive a terminal reporter or launch the CLI's browser.
func performOIDCLogin(ctx context.Context, opts oidcLoginOptions) error {
	return runOIDCLogin(ctx, opts, browserlogin.Hooks{
		Authorize: showOIDCLoginURL,
		Claims:    showClaims,
		KeyGenerated: func(thumbprint string) {
			fmt.Println(tui.SuccessMessage(fmt.Sprintf("Generated operator key (jkt %s).", thumbprint)))
		},
		Verified: func() {
			fmt.Println(tui.SuccessMessage("Access token signature and sender constraint verified."))
		},
		Enrolling: func() {
			fmt.Println(tui.InfoMessage("Requesting an operator certificate from pki-core..."))
		},
		SignedIn: func(realm string, key crypto.PublicKey) {
			fmt.Println(tui.SuccessMessage(fmt.Sprintf("Signed in to %s. API session and certificates saved.", realm)))
			fmt.Println(sessionKeyLine(keyAlgorithmName(key), "OIDC"))
		},
	})
}

func runOIDCLogin(ctx context.Context, opts oidcLoginOptions, hooks browserlogin.Hooks) error {
	hooks.Timeout = browserLoginTimeout
	hooks.RegistryError = reportRegistryError
	err := browserlogin.Run(ctx, opts, hooks)
	var missing browserlogin.MissingOption
	if errors.As(err, &missing) {
		if missing == "client-id" {
			return errors.New("--client-id is required")
		}
		return fmt.Errorf("--%s is required for OIDC login", string(missing))
	}
	if errors.Is(err, browserlogin.ErrTimeout) {
		return browserLoginTimeoutError()
	}
	return err
}

// showOIDCLoginURL opens the sign-in URL in the browser, or prints it alone on
// its line when no one is at the terminal.
func showOIDCLoginURL(authURL string) {
	if !humanPresent() {
		printLoginURLForManualOpen(authURL)
		return
	}
	fmt.Println(tui.InfoMessage("Opening your browser to sign in..."))
	fmt.Println("  " + authURL)
	if openErr := openBrowser(authURL); openErr != nil {
		fmt.Println(tui.WarningMessage("Could not open a browser automatically; open the URL above manually."))
	}
}

// CLI login warms the proof cache after the shared certificate exchange.
func refreshOIDCCertificate(ctx context.Context, auth *config.AuthConfig, lite bool) error {
	if err := cloudaccess.RefreshOIDCCertificate(ctx, auth, lite); err != nil {
		return err
	}
	timeproof.CacheProof(ctx)
	return nil
}

func showClaims(claims map[string]any, refresh bool) {
	fmt.Println()
	fmt.Println("Access token claims:")
	for _, k := range []string{"iss", "sub", "org_id", "tenant_uuid", "aud", "scope", "exp"} {
		v, ok := claims[k]
		if !ok {
			continue
		}
		// encoding/json decodes every JSON number as float64, so a numeric date
		// like exp prints as 1.785860416e+09 under %v. Render whole numbers as
		// integers, and expiries as a human-readable time as well.
		if f, isNum := v.(float64); isNum && f == math.Trunc(f) {
			if k == "exp" || k == "iat" || k == "nbf" {
				ts := time.Unix(int64(f), 0)
				fmt.Printf("  %-12s %d  (%s, in %s)\n", k, int64(f),
					ts.Format(time.RFC3339), time.Until(ts).Round(time.Second))
				continue
			}
			fmt.Printf("  %-12s %d\n", k, int64(f))
			continue
		}
		fmt.Printf("  %-12s %v\n", k, v)
	}
	if _, ok := claims["tenant_uuid"]; !ok {
		// Cloud uses this claim to map the wendy-auth realm to an organization.
		fmt.Println(tui.WarningMessage(
			"  no tenant_uuid claim — this realm is not linked to a Cloud organization."))
	}
	if refresh {
		fmt.Printf("  %-12s (present)\n", "refresh")
	}
	fmt.Println()
}
