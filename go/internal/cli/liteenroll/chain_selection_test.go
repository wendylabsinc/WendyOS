package liteenroll

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/cli/cloudrequest"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	litepb "github.com/wendylabsinc/wendy/go/proto/gen/litepb"
	"google.golang.org/protobuf/proto"
)

func TestEnrollmentUsesFirmwareChainSelection(t *testing.T) {
	classical, pq := testLiteAnchorPEM(t), testMLDSATrustPEM(t)
	auth := authFixture(t)
	for _, tc := range []struct {
		name          string
		capability    *bool
		wantAlgorithm string
		wantRoots     []byte
		explicitRoots bool
	}{
		{"legacy", nil, cloudrequest.EnrollmentChainP256, classical, false},
		{"disabled", proto.Bool(false), cloudrequest.EnrollmentChainP256, classical, false},
		{"enabled", proto.Bool(true), "", pq, false},
		{"explicit compatible roots", nil, "", classical, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var discoveredAlgorithm, anchorHeader string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					discoveredAlgorithm = r.URL.Query().Get("chain_algorithm")
					anchorHeader = r.Header.Get(liteAnchorHeader)
					if discoveredAlgorithm == cloudrequest.EnrollmentChainP256 {
						w.Header().Set(chainAlgorithmHeader, discoveredAlgorithm)
						w.Write(classical)
					} else {
						w.Write(pq)
					}
				} else if r.URL.Query().Has("chain_algorithm") {
					t.Error("chain selector leaked to HTTPS or TSA request")
				}
			}))
			defer srv.Close()
			challenge := &litepb.WendyComEnrollmentChallenge{UsbTrustSupported: true, MldsaVerificationSupported: tc.capability}
			profile := TrustProfileFromChallenge(challenge)
			cfg := &litepb.WendyConfEnrollment{DeviceId: deviceID, TenantId: tenant, CsrUrl: srv.URL + "/csr", TimeUrl: DefaultTimeURL}
			if tc.explicitRoots {
				profile = profile.WithExistingDeviceIssuer()
				cfg.DeviceRoots = classical
			}
			if err := discoverTrustForProfile(context.Background(), defaultTSATestClient(t, srv, nil), cfg, srv.URL+"/cacerts", profile, nil); err != nil {
				t.Fatal(err)
			}
			if discoveredAlgorithm != tc.wantAlgorithm || !bytes.Equal(cfg.DeviceRoots, tc.wantRoots) {
				t.Fatalf("discovered chain = %q, want %q with matching roots", discoveredAlgorithm, tc.wantAlgorithm)
			}
			if wantHeader := tc.wantAlgorithm != "" && !tc.explicitRoots; (anchorHeader == liteAnchorIssued) != wantHeader {
				t.Fatalf("%s = %q on the P-256 discovery request: %t", liteAnchorHeader, anchorHeader, wantHeader)
			}
			if err := CheckTrustSupport(cfg, challenge); err != nil {
				t.Fatal(err)
			}
			cloud := &fakeEnrollment{reply: &cloudpb.EnrollDeviceResponse{CredentialKind: "enrollment_token", TokenValue: "test-token", ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339)}}
			if _, err := Mint(context.Background(), cloud, auth, cfg, "lite-test", nil, profile); err != nil {
				t.Fatal(err)
			}
			parts := strings.Split(string(cloud.request.EnrollmentRequestJws), ".")
			payload, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatal(err)
			}
			var claims struct {
				ChainAlgorithm string `json:"chain_algorithm"`
			}
			if err := json.Unmarshal(payload, &claims); err != nil {
				t.Fatal(err)
			}
			if claims.ChainAlgorithm != discoveredAlgorithm {
				t.Fatalf("token requested chain %q, discovered %q", claims.ChainAlgorithm, discoveredAlgorithm)
			}
		})
	}
}

func TestEnrollmentReportsDegradedMeshTrust(t *testing.T) {
	classical := testLiteAnchorPEM(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			return
		}
		if r.URL.Query().Get("chain_algorithm") == "" {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(chainAlgorithmHeader, cloudrequest.EnrollmentChainP256)
		_, _ = w.Write(classical)
	}))
	t.Cleanup(srv.Close)
	challenge := &litepb.WendyComEnrollmentChallenge{UsbTrustSupported: true, MeshTrustSupported: true}
	cfg := &litepb.WendyConfEnrollment{DeviceId: deviceID, TenantId: tenant, CsrUrl: srv.URL + "/csr", TimeUrl: DefaultTimeURL}
	var meshErr error
	err := discoverTrustForProfile(t.Context(), defaultTSATestClient(t, srv, nil), cfg, srv.URL+"/cacerts",
		TrustProfileFromChallenge(challenge), func(err error) { meshErr = err })
	if err != nil || meshErr == nil || !strings.Contains(meshErr.Error(), "503") || !bytes.Equal(cfg.DeviceRoots, classical) {
		t.Fatalf("wanted usable P-256 enrollment with a separately reported EST failure: enrollment=%v mesh=%v", err, meshErr)
	}
}

func TestExplicitRootsRetainFirmwareAlgorithmRestrictions(t *testing.T) {
	profile := TrustProfileFromChallenge(nil).WithExistingDeviceIssuer()
	if profile.chainAlgorithm() != "" {
		t.Fatal("explicit roots selected a different issuer")
	}
	if err := validateTrustBundleForProfile(testMLDSATrustPEM(t), profile); err == nil {
		t.Fatal("explicit roots bypassed firmware algorithm restrictions")
	}
}

func TestBuiltInRootsPreserveConfiguredIssuer(t *testing.T) {
	cfg := &litepb.WendyConfEnrollment{DeviceId: deviceID, TenantId: tenant}
	cloud := &fakeEnrollment{reply: &cloudpb.EnrollDeviceResponse{CredentialKind: "enrollment_token", TokenValue: "test-token", ExpiresAt: time.Now().Add(time.Minute).Format(time.RFC3339)}}
	if _, err := Mint(context.Background(), cloud, authFixture(t), cfg, "lite-test", nil, TrustProfile{}); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(string(cloud.request.EnrollmentRequestJws), ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if _, selected := claims["chain_algorithm"]; selected {
		t.Fatal("selected a new authority without provisioning its roots")
	}
}

func TestDiscoveryRequiresP256ConfirmationBeforeMint(t *testing.T) {
	root := testLiteAnchorPEM(t)
	for _, headers := range [][]string{nil, {"ML_DSA_65"}, {"ECDSA_P256", "ECDSA_P256"}} {
		t.Run(strings.Join(headers, ","), func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Error("discovery continued after unconfirmed P-256 selection")
				}
				for _, value := range headers {
					w.Header().Add(chainAlgorithmHeader, value)
				}
				w.Write(root)
			}))
			defer srv.Close()
			cfg := &litepb.WendyConfEnrollment{CsrUrl: srv.URL + "/csr", TenantId: tenant, TimeUrl: DefaultTimeURL}
			before := proto.Clone(cfg)
			if err := discoverTrust(context.Background(), srv.Client(), cfg, srv.URL+"/cacerts"); err == nil {
				t.Fatal("accepted an unconfirmed issuer selection")
			}
			if !proto.Equal(cfg, before) {
				t.Fatal("unconfirmed discovery published trust")
			}
		})
	}
}

func TestDiscoveryRejectsConflictingChainSelection(t *testing.T) {
	client := &http.Client{Transport: discoveryRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("conflicting chain selection reached the network")
		return nil, nil
	})}
	for _, query := range []string{"chain_algorithm=ML_DSA_65", "chain_algorithm=ECDSA_P256&chain_algorithm=ECDSA_P256", "chain_algorithm=", "broken=%zz"} {
		cfg := &litepb.WendyConfEnrollment{CsrUrl: "https://csr.example/v1/" + tenant, TimeUrl: DefaultTimeURL}
		before := proto.Clone(cfg)
		if err := discoverTrust(context.Background(), client, cfg, "https://est.example/cacerts?"+query); err == nil {
			t.Fatalf("accepted conflicting query %q", query)
		}
		if !proto.Equal(cfg, before) {
			t.Fatal("failed discovery changed enrollment configuration")
		}
	}
}
