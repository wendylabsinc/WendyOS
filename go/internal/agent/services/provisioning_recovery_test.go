package services

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"go.uber.org/zap"
)

// Use a genuinely expired peer, not a future clock passed to RenewIfDue.
func expireForRecovery(t *testing.T, svc *ProvisioningService, ca renewCA) *ProvisioningService {
	t.Helper()
	state, err := svc.readProvisioningState()
	if err != nil {
		t.Fatal(err)
	}
	old, err := storedDeviceLeaf(state.CertPEM)
	if err != nil {
		t.Fatal(err)
	}
	state.CertPEM = ca.issue(t, old.PublicKey, time.Now().Add(-90*24*time.Hour), time.Now().Add(-time.Hour))
	if err := svc.saveState(state); err != nil {
		t.Fatal(err)
	}
	return NewProvisioningService(zap.NewNop(), svc.configPath)
}

func TestRecoveryResumesWithIdenticalCSRAndImmediatelyRenews(t *testing.T) {
	for name, generate := range map[string]func() (string, error){"P256": certs.GenerateKeyPair, "MLDSA65": certs.GenerateMLDSAKeyPair} {
		t.Run(name, func(t *testing.T) {
			key, err := generate()
			if err != nil {
				t.Fatal(err)
			}
			ca := newRenewCA(t)
			var requests atomic.Int32
			var requested atomic.Value
			signer, err := certs.ParseSigningPrivateKeyPEM([]byte(key))
			if err != nil {
				t.Fatal(err)
			}
			short := ca.issue(t, signer.Public(), time.Now(), time.Now().Add(5*time.Minute))
			f, endpoint, roots := startFakeRenew(t, func(w http.ResponseWriter, csr *x509.CertificateRequest) {
				switch requests.Add(1) {
				case 1:
					requested.Store(csr.Raw)
					renewJSON(t, w, http.StatusAccepted, map[string]string{"detail": "pending"})
				case 2:
					if !bytes.Equal(csr.Raw, requested.Load().([]byte)) {
						t.Error("pickup did not reuse the original CSR")
					}
					renewJSON(t, w, http.StatusOK, map[string]string{"certificate": short + ca.pem})
				case 3:
					renewed(t, ca)(w, csr)
				default:
					t.Error("unexpected request")
				}
			})
			svc, dir, _ := enrolledForRenewalWithKey(t, ca, endpoint, roots, key)
			svc = expireForRecovery(t, svc, ca)
			expired, err := storedDeviceLeaf(svc.certPEM)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := svc.RenewIfDue(t.Context(), time.Now()); ok || !errors.Is(err, errApprovalPending) {
				t.Fatalf("first request = %v, %v", ok, err)
			}
			if !f.presented[0].Equal(expired) {
				t.Fatal("missing expired peer")
			}
			csrIsForKey(t, f.csr, []byte(key))
			state, err := svc.readProvisioningState()
			if err != nil {
				t.Fatal(err)
			}
			block, _ := pem.Decode([]byte(state.RecoveryCSR))
			if block == nil || !bytes.Equal(block.Bytes, f.csr.Raw) || state.CertPEM != svc.certPEM || state.KeyPEM != "" {
				t.Fatal("pending request did not preserve the original identity and signed CSR")
			}
			restarted := NewProvisioningService(zap.NewNop(), dir)
			if ok, err := restarted.RenewIfDue(t.Context(), time.Now()); !ok || err != nil {
				t.Fatalf("pickup and renewal = %v, %v", ok, err)
			}
			issued, err := storedDeviceLeaf(short)
			if err != nil {
				t.Fatal(err)
			}
			if f.requests.Load() != 3 || !f.presented[0].Equal(issued) {
				t.Fatal("short-lived identity was not immediately exchanged")
			}
			state, err = restarted.readProvisioningState()
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := storedDeviceLeaf(state.CertPEM)
			if err != nil {
				t.Fatal(err)
			}
			if state.RecoveryCSR != "" || state.RenewAfterRecovery || !leaf.NotAfter.After(time.Now().Add(renewCheckInterval)) {
				t.Fatal("recovery failed to install a durable identity")
			}
			_, _, persisted := NewProvisioningService(zap.NewNop(), dir).ProvisioningCerts()
			if string(persisted) != key {
				t.Fatal("device key changed")
			}
		})
	}
}

func TestRecoveryDenialKeepsSameRequestAndIdentity(t *testing.T) {
	ca := newRenewCA(t)
	f, endpoint, roots := startFakeRenew(t, func(w http.ResponseWriter, _ *x509.CertificateRequest) {
		renewJSON(t, w, http.StatusForbidden, map[string]string{"detail": "operator denied"})
	})
	svc, dir, _ := enrolledForRenewal(t, ca, endpoint, roots)
	svc = expireForRecovery(t, svc, ca)
	var first []byte
	for range 2 {
		restarted := NewProvisioningService(zap.NewNop(), dir)
		ok, err := restarted.RenewIfDue(t.Context(), time.Now())
		if ok || !errors.Is(err, errRenewalDenied) || errors.Is(err, errRecoveryRetry) || restarted.certPEM != svc.certPEM {
			t.Fatalf("denial changed identity or scheduled fast retry: %v, %v", ok, err)
		}
		if first != nil && !bytes.Equal(first, f.csr.Raw) {
			t.Fatal("restart submitted a different request")
		}
		first = f.csr.Raw
	}
}

func TestRecoveryRestartsDuringOrdinaryRenewal(t *testing.T) {
	ca := newRenewCA(t)
	var count atomic.Int32
	f, endpoint, roots := startFakeRenew(t, func(w http.ResponseWriter, csr *x509.CertificateRequest) {
		switch count.Add(1) {
		case 1:
			leaf := ca.issue(t, csr.PublicKey, time.Now(), time.Now().Add(5*time.Minute))
			renewJSON(t, w, http.StatusOK, map[string]string{"certificate": leaf})
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			renewed(t, ca)(w, csr)
		}
	})
	svc, dir, _ := enrolledForRenewal(t, ca, endpoint, roots)
	svc = expireForRecovery(t, svc, ca)
	if ok, err := svc.RenewIfDue(t.Context(), time.Now()); ok || !errors.Is(err, errRecoveryRetry) {
		t.Fatalf("transient failure = %v, %v", ok, err)
	}
	restarted := NewProvisioningService(zap.NewNop(), dir)
	short, err := storedDeviceLeaf(restarted.certPEM)
	if err != nil || renewalDue(short, time.Now()) {
		t.Fatalf("missing short-lived identity: %v", err)
	}
	if ok, err := restarted.RenewIfDue(t.Context(), time.Now()); !ok || err != nil || !f.presented[0].Equal(short) || f.requests.Load() != 3 {
		t.Fatalf("ordinary renewal did not resume: %v, %v", ok, err)
	}
}

func TestRecoveryConsumedRequiresFreshRequestForSameKey(t *testing.T) {
	ca := newRenewCA(t)
	var requests atomic.Int32
	f, endpoint, roots := startFakeRenew(t, func(w http.ResponseWriter, _ *x509.CertificateRequest) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	svc, dir, _ := enrolledForRenewal(t, ca, endpoint, roots)
	svc = expireForRecovery(t, svc, ca)
	if ok, err := svc.RenewIfDue(t.Context(), time.Now()); ok || !errors.Is(err, errRecoveryConsumed) || !errors.Is(err, errRecoveryRetry) {
		t.Fatalf("lost response = %v, %v", ok, err)
	}
	oldCSR := f.csr.Raw
	restarted := NewProvisioningService(zap.NewNop(), dir)
	if ok, err := restarted.RenewIfDue(t.Context(), time.Now()); ok || !errors.Is(err, errApprovalPending) {
		t.Fatalf("retry = %v, %v", ok, err)
	}
	if bytes.Equal(f.csr.Raw, oldCSR) || restarted.certPEM != svc.certPEM {
		t.Fatal("expected a new request under the same identity")
	}
	csrIsForKey(t, f.csr, svc.keyPEM)
}

func TestRecoveryRejectsMismatchedSavedCSR(t *testing.T) {
	ca := newRenewCA(t)
	f, endpoint, roots := startFakeRenew(t, renewed(t, ca))
	svc, _, _ := enrolledForRenewal(t, ca, endpoint, roots)
	svc = expireForRecovery(t, svc, ca)
	other, err := certs.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := certs.GenerateCSR([]byte(other), "sim", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.replaceRecoveryCSR(svc.certPEM, "", csr); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.RenewIfDue(t.Context(), time.Now()); ok || err == nil || f.requests.Load() != 0 {
		t.Fatalf("mismatched CSR = %v, %v, requests=%d", ok, err, f.requests.Load())
	}
}
