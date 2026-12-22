package liteenroll

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/cloudrequest"
	litepb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
)

// pkiStub is an HTTPS pki-core stand-in that records the correlation id of
// each request by method.
func pkiStub(t *testing.T, get func(http.ResponseWriter)) (*httptest.Server, func() map[string]string) {
	t.Helper()
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.Method] = r.Header.Get("x-correlation-id")
		mu.Unlock()
		if r.Method == http.MethodGet {
			get(w)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

func refuse(w http.ResponseWriter) { http.Error(w, "refused", http.StatusInternalServerError) }

// The Lite device CA chain fetch goes through the shared client and reports
// the id pki-core received.
func TestLiteDeviceCAChainFailureCarriesTheReceivedCorrelationID(t *testing.T) {
	srv, got := pkiStub(t, refuse)
	orig := http.DefaultTransport // what the shared client sends through
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = orig })
	_, err := fetchLiteDeviceCAChain(context.Background(), srv.URL)
	if id := got()[http.MethodGet]; id == "" || cloudrequest.ErrorCorrelationID(err) != id {
		t.Fatalf("error %v, pki-core received id %q; want the error to carry it", err, id)
	}
}

// CA discovery sends an id on the EST fetch only, and a refused fetch reports
// it. The probes that only read a target's TLS roots send none.
func TestCADiscoveryCorrelatesOnlyTheESTFetch(t *testing.T) {
	root := testTrustPEM(t, true, time.Now().Add(time.Hour))
	srv, got := pkiStub(t, func(w http.ResponseWriter) {
		w.Header().Set(chainAlgorithmHeader, "ECDSA_P256")
		_, _ = w.Write(root)
	})
	cfg := &litepb.WendyConfEnrollment{CsrUrl: srv.URL + "/csr", TimeUrl: "roughtime"}
	if err := discoverTrust(context.Background(), srv.Client(), cfg, srv.URL+"/cacerts"); err != nil {
		t.Fatal(err)
	}
	if ids := got(); ids[http.MethodGet] == "" || ids[http.MethodHead] != "" {
		t.Fatalf("received ids %q, want one on the EST GET and none on the HEAD probe", ids)
	}

	srv, got = pkiStub(t, refuse)
	cfg = &litepb.WendyConfEnrollment{CsrUrl: srv.URL + "/csr", TimeUrl: "roughtime"}
	err := discoverTrust(context.Background(), srv.Client(), cfg, srv.URL+"/cacerts")
	if id := got()[http.MethodGet]; id == "" || cloudrequest.ErrorCorrelationID(err) != id {
		t.Fatalf("error %v, pki-core received id %q; want the error to carry it", err, id)
	}
}
