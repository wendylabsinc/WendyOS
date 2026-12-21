package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/acmeenroll"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func bakedACMEFixture(t *testing.T) string {
	t.Helper()
	oldWait := waitForFirstBootACME
	t.Cleanup(func() { waitForFirstBootACME = oldWait })
	waitForFirstBootACME = func(context.Context, string, *zap.Logger) error { return nil }
	req := acmeProvisionRequest()
	data, err := json.Marshal(map[string]string{
		"directoryURL": req.DirectoryUrl, "deviceID": req.DeviceId,
		"eabKeyID": req.EabKeyId, "eabHMACKey": req.EabHmacKey, "cloudHost": req.CloudHost,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "acme-enrollment.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestACMEFirstBootCompletesByDefaultAndConsumesHandoff(t *testing.T) {
	path := bakedACMEFixture(t)
	dir := t.TempDir()
	svc := NewProvisioningService(zap.NewNop(), dir)
	called := false
	svc.OnProvisioned = func(string, string, []byte) { called = true }
	attempts := 0
	stubACMEEnroll(t, func(_ context.Context, cfg acmeenroll.Config, _ string, _ []byte) (string, string, error) {
		attempts++
		if cfg.DeviceID != acmeProvisionRequest().DeviceId {
			t.Fatal("baked PKI identity changed")
		}
		if _, err := os.Stat(filepath.Join(dir, "acme-first-boot-attempt.json")); err != nil {
			t.Fatal("attempt was not recorded before redemption")
		}
		return "leaf", "chain", nil
	})
	v2 := NewProvisioningServiceV2(svc)
	v2.ApplyACMEEnrollmentFile(context.Background(), path)
	if !called || attempts != 1 {
		t.Fatal("first boot did not complete provisioning")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("successful handoff was not consumed")
	}
	state, err := os.ReadFile(filepath.Join(dir, "provisioning.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), "/device/sim") || strings.Contains(string(state), acmeProvisionRequest().EabHmacKey) {
		t.Fatal("identity was lost or secret leaked into state")
	}
	v2.ApplyACMEEnrollmentFile(context.Background(), path)
	if attempts != 1 {
		t.Fatal("successful first boot was repeated")
	}
}

func TestACMEFirstBootFailurePreservesMaterialAndBlocksRestartRetry(t *testing.T) {
	path := bakedACMEFixture(t)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	core, logs := observer.New(zap.WarnLevel)
	attempts := 0
	stubACMEEnroll(t, func(_ context.Context, _ acmeenroll.Config, account string, _ []byte) (string, string, error) {
		attempts++
		if err := os.WriteFile(account, []byte("fixture-account-key"), 0o600); err != nil {
			t.Fatal(err)
		}
		return "", "", errors.New("upstream included " + acmeProvisionRequest().EabHmacKey)
	})
	NewProvisioningServiceV2(NewProvisioningService(zap.New(core), dir)).ApplyACMEEnrollmentFile(context.Background(), path)
	// A fresh service simulates process restart, not merely a second call.
	NewProvisioningServiceV2(NewProvisioningService(zap.New(core), dir)).ApplyACMEEnrollmentFile(context.Background(), path)
	if attempts != 1 {
		t.Fatal("uncertain issuance automatically retried")
	}
	retained, err := os.ReadFile(path)
	if err != nil || string(retained) != string(original) {
		t.Fatal("failed enrollment lost its credential")
	}
	for _, name := range []string{"device-key.pem", "acme-account-key.pem", "acme-first-boot-attempt.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("recovery material lost: %s", name)
		}
	}
	for _, entry := range logs.All() {
		data, _ := json.Marshal(entry.ContextMap())
		if strings.Contains(entry.Message+string(data), acmeProvisionRequest().EabHmacKey) {
			t.Fatal("upstream credential leaked to logs")
		}
	}
}

func TestStagedEnrollmentCancellationBeforeRegistrationAllowsRetry(t *testing.T) {
	for _, phase := range []string{"issuer discovery", "ACME nonce"} {
		t.Run(phase, func(t *testing.T) {
			path := bakedACMEFixture(t)
			dir := t.TempDir()
			service := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), dir))
			bake, err := service.readStagedACME(path)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			oldFetch := fetchLiteIssuers
			t.Cleanup(func() { fetchLiteIssuers = oldFetch })
			if phase == "issuer discovery" {
				fetchLiteIssuers = func(ctx context.Context, _ *url.URL, _ *http.Client) (string, error) {
					cancel()
					return "", ctx.Err()
				}
			} else {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.Method {
					case http.MethodGet:
						base := "http://" + r.Host
						fmt.Fprintf(w, `{"newNonce":%q,"newAccount":%q,"newOrder":%q}`, base+"/nonce", base+"/account", base+"/order")
					case http.MethodHead:
						cancel()
					default:
						t.Errorf("unexpected ACME request %s %s", r.Method, r.URL.Path)
						http.Error(w, "registration must not start", http.StatusBadRequest)
					}
				}))
				defer server.Close()
				reqURL, _ := url.Parse(bake.DirectoryURL)
				bake.DirectoryURL = server.URL + reqURL.Path
			}
			if _, err := service.applyStagedACME(ctx, path, bake); status.Code(err) != codes.Canceled {
				t.Fatalf("staged cancellation returned %v", err)
			}
			if _, err := os.Stat(service.stagedAttemptPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("cancellation left an attempt marker: %v", err)
			}
			if err := service.stagedACMEFinished.Err(); err != nil {
				t.Fatal("cancellation stopped the first-boot waiter")
			}

			restarted := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), dir))
			bake, err = restarted.readStagedACME(path)
			if err != nil {
				t.Fatalf("credential is unavailable after restart: %v", err)
			}
			fetchLiteIssuers = func(context.Context, *url.URL, *http.Client) (string, error) { return "", nil }
			stubACMEEnroll(t, func(context.Context, acmeenroll.Config, string, []byte) (string, string, error) {
				return "leaf", "chain", nil
			})
			if _, err := restarted.applyStagedACME(t.Context(), path, bake); err != nil {
				t.Fatalf("retry with the staged credential failed: %v", err)
			}
		})
	}
}

func TestStagedRegistrationDialFailureLeavesHandoffRetryable(t *testing.T) {
	var posts, dials atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		// The directory supplies a nonce, then closes its connection. The
		// next dial would carry the registration, and the cable is gone.
		w.Header().Set("Connection", "close")
		w.Header().Set("Replay-Nonce", "b2ZmbGluZS1maXh0dXJl")
		base := "https://" + r.Host
		fmt.Fprintf(w, `{"newNonce":%q,"newAccount":%q,"newOrder":%q}`, base+"/nonce", base+"/account", base+"/order")
	}))
	defer server.Close()
	path := bakedACMEFixture(t)
	service := NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), t.TempDir()))
	bake, err := service.readStagedACME(path)
	if err != nil {
		t.Fatal(err)
	}
	bake.DirectoryURL = server.URL + "/11111111-1111-4111-8111-111111111111/acme/directory"
	transport := server.Client().Transport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) > 1 {
			return nil, errors.New("USB disconnected before registration dial")
		}
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, addr)
	}
	bake.HTTPClient = &http.Client{Transport: transport}
	if _, err := service.applyStagedACME(t.Context(), path, bake); err == nil || dials.Load() != 2 || posts.Load() != 0 {
		t.Fatalf("enrollment = %v, dials = %d, registration POSTs = %d", err, dials.Load(), posts.Load())
	}
	if _, err := service.readStagedACME(path); err != nil || service.stagedACMEFinished.Err() != nil {
		t.Fatalf("handoff cannot be retried: %v", err)
	}
}

func TestACMEFirstBootRefusalsPreserveHandoff(t *testing.T) {
	for _, reason := range []string{"invalid", "already provisioned", "legacy conflict", "marker unavailable", "previous attempt"} {
		t.Run(reason, func(t *testing.T) {
			path := bakedACMEFixture(t)
			dir := t.TempDir()
			svc := NewProvisioningService(zap.NewNop(), dir)
			stubACMEEnroll(t, func(context.Context, acmeenroll.Config, string, []byte) (string, string, error) {
				t.Fatal("refused handoff spent a credential")
				return "", "", nil
			})
			switch reason {
			case "invalid":
				if err := os.WriteFile(path, []byte(`{"eabHMACKey":"private-fixture"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "already provisioned":
				svc.enrolled = true
			case "legacy conflict":
				if err := os.WriteFile(filepath.Join(dir, enrollmentFileName), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "marker unavailable":
				svc.configPath = filepath.Join(dir, "not-a-directory")
				if err := os.WriteFile(svc.configPath, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			case "previous attempt":
				if err := os.WriteFile(filepath.Join(dir, "acme-first-boot-attempt.json"), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			NewProvisioningServiceV2(svc).ApplyACMEEnrollmentFile(context.Background(), path)
			if _, err := os.Stat(path); err != nil {
				t.Fatal("refusal removed staged credential")
			}
			if _, err := os.Stat(filepath.Join(dir, "device-key.pem")); !os.IsNotExist(err) {
				t.Fatal("refusal generated a device key")
			}
		})
	}
}

func TestACMEFirstBootWaitsBeforeRecordingAttempt(t *testing.T) {
	for _, online := range []bool{false, true} {
		t.Run(fmt.Sprint(online), func(t *testing.T) {
			path := bakedACMEFixture(t)
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waited := false
			waitForFirstBootACME = func(ctx context.Context, directory string, _ *zap.Logger) error {
				waited = true
				if directory != acmeProvisionRequest().DirectoryUrl {
					t.Fatal("wrong connectivity target")
				}
				for _, name := range []string{"acme-first-boot-attempt.json", "device-key.pem", "acme-account-key.pem"} {
					if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatalf("offline boot created %s", name)
					}
				}
				if !online {
					cancel()
					return ctx.Err()
				}
				return nil
			}
			attempts := 0
			stubACMEEnroll(t, func(context.Context, acmeenroll.Config, string, []byte) (string, string, error) {
				attempts++
				if !waited {
					t.Fatal("enrollment started before connectivity")
				}
				return "leaf", "chain", nil
			})
			NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), dir)).ApplyACMEEnrollmentFile(ctx, path)
			if !waited {
				t.Fatal("first boot did not wait for connectivity")
			}
			if online && attempts != 1 {
				t.Fatal("enrollment did not start after connectivity")
			}
			if !online {
				if attempts != 0 {
					t.Fatal("offline boot attempted enrollment")
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatal("offline boot lost its handoff")
				}
				// A later boot can still complete the first enrollment attempt.
				waitForFirstBootACME = func(context.Context, string, *zap.Logger) error { return nil }
				NewProvisioningServiceV2(NewProvisioningService(zap.NewNop(), dir)).ApplyACMEEnrollmentFile(context.Background(), path)
				if attempts != 1 {
					t.Fatal("offline boot blocked later enrollment")
				}
			}
		})
	}
}

func TestWaitForACMEDirectoryRetriesOnlyPublicDiscovery(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodGet || r.URL.Path != "/directory" || r.ContentLength > 0 {
			t.Error("connectivity probe attempted credential redemption")
		}
		if requests == 1 {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"newNonce":"/nonce","newAccount":"/account","newOrder":"/order"}`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := waitForACMEDirectory(ctx, server.URL+"/directory", time.Millisecond, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if requests < 2 {
		t.Fatal("connectivity failure was not retried")
	}
}

func TestWaitForACMEDirectoryCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	defer cancel()
	if err := waitForACMEDirectory(ctx, server.URL, time.Hour, zap.NewNop()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

// A non-network failure is logged with its reason, once per distinct reason,
// so a wrong directory URL or unset clock does not read as "no network".
func TestWaitForACMEDirectoryLogsFailureReasons(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch {
		case requests <= 3:
			http.NotFound(w, r)
		case requests == 4:
			http.Error(w, "captive portal", http.StatusForbidden)
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"newNonce":"/nonce","newAccount":"/account","newOrder":"/order"}`)
		}
	}))
	defer server.Close()
	core, logs := observer.New(zap.InfoLevel)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := waitForACMEDirectory(ctx, server.URL+"/directory", time.Millisecond, zap.New(core)); err != nil {
		t.Fatal(err)
	}
	retries := logs.FilterMessage("ACME directory not reachable yet; retrying").All()
	if len(retries) != 2 {
		t.Fatalf("logged %d retry lines for two distinct reasons", len(retries))
	}
	for i, want := range []string{"404", "403"} {
		if reason, _ := retries[i].ContextMap()["error"].(string); !strings.Contains(reason, want) {
			t.Fatalf("retry %d reason %q does not name %s", i, reason, want)
		}
	}
	if logs.FilterMessage("ACME directory reachable; starting first-boot enrollment").Len() != 1 {
		t.Fatal("recovery after failed probes was not logged")
	}
}

// An enrollment that completes while the handoff waits leaves the handoff
// unspent and says so.
func TestACMEFirstBootStandsDownWhenEnrolledWhileWaiting(t *testing.T) {
	path := bakedACMEFixture(t)
	dir := t.TempDir()
	core, logs := observer.New(zap.WarnLevel)
	svc := NewProvisioningService(zap.New(core), dir)
	waitForFirstBootACME = func(context.Context, string, *zap.Logger) error {
		svc.mu.Lock()
		svc.enrolled = true
		svc.mu.Unlock()
		return nil
	}
	stubACMEEnroll(t, func(context.Context, acmeenroll.Config, string, []byte) (string, string, error) {
		t.Fatal("handoff spent after another enrollment completed")
		return "", "", nil
	})
	NewProvisioningServiceV2(svc).ApplyACMEEnrollmentFile(context.Background(), path)
	if _, err := os.Stat(filepath.Join(dir, "acme-first-boot-attempt.json")); !os.IsNotExist(err) {
		t.Fatal("unused handoff recorded an attempt")
	}
	if logs.FilterMessageSnippet("enrolled by another request").Len() != 1 {
		t.Fatalf("stand-down was not logged: %v", logs.All())
	}
}

// Another enrollment can finish between the caller's check and the
// provisioning lock. The staged attempt reports that instead of a retry.
func TestStagedEnrollmentReportsEnrollmentByAnotherRequest(t *testing.T) {
	path := bakedACMEFixture(t)
	dir := t.TempDir()
	svc := NewProvisioningService(zap.NewNop(), dir)
	v2 := NewProvisioningServiceV2(svc)
	bake, err := v2.readStagedACME(path)
	if err != nil {
		t.Fatal(err)
	}
	stubACMEEnroll(t, func(context.Context, acmeenroll.Config, string, []byte) (string, string, error) {
		t.Fatal("handoff spent after another enrollment completed")
		return "", "", nil
	})
	svc.mu.Lock()
	svc.enrolled = true
	svc.mu.Unlock()
	_, err = v2.applyStagedACME(t.Context(), path, bake)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "enrolled by another request") {
		t.Fatalf("staged attempt after another enrollment = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("unused handoff was not retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "acme-first-boot-attempt.json")); !os.IsNotExist(err) {
		t.Fatal("unused handoff recorded an attempt")
	}
}
