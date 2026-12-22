package cloudrelay

import (
	"context"
	"net/http"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest/cloudrequesttest"
)

// The Cloud grant JWKS fetch sends a correlation id through whatever client
// the verifier has, and a refused fetch reports the id Cloud received.
func TestGrantKeyFetchCarriesTheReceivedCorrelationID(t *testing.T) {
	srv := cloudrequesttest.HTTP(t, http.StatusInternalServerError)
	v := &Verifier{Issuer: srv.Addr, HTTP: &http.Client{}}
	_, err := v.fetchKeys(context.Background())
	srv.Check(t, err)
}
