package enrollflow

import (
	"fmt"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"time"
)

// Check again at the enrollment boundary: callers other than the command must
// also stop before prompting for a name or minting a one-use enrollment token.
func ValidateCertificate(auth *config.AuthConfig, now time.Time, expired error) error {
	if auth == nil || len(auth.Certificates) == 0 {
		return fmt.Errorf("selected auth entry has no certificates; run 'wendy auth login --email <your-email>'")
	}
	notAfter, err := cloudaccess.LeafNotAfter(auth.Certificates[0].PemCertificate)
	if err != nil {
		return fmt.Errorf("cannot read enrollment certificate; sign in again with 'wendy auth login --email <your-email>': %w", err)
	}
	if !now.Before(notAfter) {
		return fmt.Errorf("cannot enroll with %s: %w (expired on %s); run 'wendy auth login --email <your-email>' and retry enrollment; no logout is needed", auth.CloudGRPC, expired, notAfter.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return nil
}
