package commands

import (
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudtransport"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// Tunnel request signatures use the primary operator identity. An explicitly
// supplied signing pair must belong to the active session's operator principal.
func tunnelPrincipalSigner(auth *config.AuthConfig) (func([]byte) ([]byte, error), error) {
	return cloudtransport.PrincipalSigner(auth)
}
