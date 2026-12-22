package commands

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/cloudaccess"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/dialfailure"
)

func rotatingOAuthSession(t *testing.T) (*config.AuthConfig, *atomic.Int32) {
	t.Helper()
	t.Setenv("WENDY_SECRET_STORE", "file")
	keyPEM, err := certs.GenerateMLDSAKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := cloudaccess.OperatorJWKThumbprint(key)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	calls := new(atomic.Int32)
	var issuer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/.well-known/openid-configuration" {
			_ = json.NewEncoder(w).Encode(cloudaccess.OIDCProviderMetadata{
				Issuer: issuer, AuthorizationEndpoint: issuer + "/authorize", TokenEndpoint: issuer + "/token",
				JWKSURI: issuer + "/jwks",
			})
			return
		}
		if r.URL.Path == "/jwks" {
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []cloudaccess.OIDCJWK{testES256JWK(authority, "authority")}})
			return
		}
		if r.URL.Path != "/token" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		if calls.Add(1) != 1 || r.Form.Get("refresh_token") != "refresh-1" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		if r.Header.Get("DPoP") == "" {
			t.Error("refresh omitted DPoP proof")
		}
		claims := map[string]any{
			"iss": issuer, "aud": "https://cloud.example/api", "sub": "user-1",
			"exp": time.Now().Add(time.Hour).Unix(), "cnf": map[string]string{"jkt": thumbprint},
		}
		_ = json.NewEncoder(w).Encode(cloudaccess.OIDCTokenResponse{
			AccessToken: testES256Token(t, authority, "authority", claims), RefreshToken: "refresh-2", ExpiresIn: 3600, TokenType: "DPoP",
		})
	}))
	issuer = server.URL
	t.Cleanup(server.Close)
	auth := &config.AuthConfig{
		CloudDashboard: "https://cloud.example", CloudGRPC: "cloud.example:443",
		OAuthIssuer: issuer, OAuthClientID: "wendy-cli", OAuthResource: "https://cloud.example/api",
		OAuthExpiresAt: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		APIKey:         "expired-api-token", RefreshToken: "refresh-1", DPoPPrivateKey: keyPEM,
	}
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	return auth, calls
}

func checkRefreshedCloudContext(ctx context.Context, auth *config.AuthConfig) error {
	// The refreshed token now reaches an RPC through the DPoP token provider
	// (a cnf-bound token is never sent as Bearer, WDY-3107). The provider drives
	// the refresh under the shared lock and returns the refreshed access token.
	token, _, err := cliDPoPTokenProvider(auth)(ctx)
	if err != nil {
		return err
	}
	if len(strings.Split(token, ".")) != 3 || token == "expired-api-token" {
		return fmt.Errorf("provider did not return the refreshed access token: %q", token)
	}
	return nil
}

func TestOAuthRefreshConcurrentCloudContexts(t *testing.T) {
	auth, calls := rotatingOAuthSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const workers = 6
	results := make(chan error, workers)
	for range workers {
		go func() { results <- checkRefreshedCloudContext(ctx, auth) }()
	}
	for range workers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh token consumed %d times, want 1", calls.Load())
	}
	if auth.APIKey != "expired-api-token" {
		t.Fatal("cloudContext mutated the shared auth entry")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth[0].RefreshToken != "refresh-2" {
		t.Fatal("rotated refresh token was not persisted")
	}
}

// Each child loads the stale token before telling the parent it is ready.
// The parent then starts both calls, so this exercises an actual filesystem
// lock and reload across processes, not just goroutine synchronization.
func TestOAuthRefreshProcessHelper(t *testing.T) {
	if os.Getenv("WENDY_OAUTH_REFRESH_TEST_CHILD") == "config-update" {
		t.Setenv("WENDY_CONFIG_DIR", os.Getenv("WENDY_OAUTH_REFRESH_TEST_CONFIG_DIR"))
		if err := config.Update(func(cfg *config.Config) (bool, error) {
			fmt.Println("ready") // config.lock held; old refresh handle loaded.
			if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
				return false, err
			}
			cfg.DefaultBuildHost = "chosen-during-checkpoint"
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if os.Getenv("WENDY_OAUTH_REFRESH_TEST_CHILD") != "1" {
		return
	}
	// TestMain isolates HOME for every test process. Restore the shared test
	// config directory explicitly after that initialization.
	t.Setenv("HOME", os.Getenv("WENDY_OAUTH_REFRESH_TEST_HOME"))
	cfg, err := config.Load()
	if err != nil || len(cfg.Auth) != 1 {
		t.Fatalf("loading child auth: %v", err)
	}
	fmt.Println("ready")
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := checkRefreshedCloudContext(ctx, &cfg.Auth[0]); err != nil {
		t.Fatal(err)
	}
}

func TestOAuthRefreshAcrossProcesses(t *testing.T) {
	_, calls := rotatingOAuthSession(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type child struct {
		cmd    *exec.Cmd
		stdin  io.WriteCloser
		stdout *bufio.Scanner
	}
	var children []child
	for range 2 {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestOAuthRefreshProcessHelper$")
		cmd.Env = append(os.Environ(), "WENDY_OAUTH_REFRESH_TEST_CHILD=1", "WENDY_OAUTH_REFRESH_TEST_HOME="+os.Getenv("HOME"))
		cmd.Stderr = os.Stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(stdout)
		if !scanner.Scan() || scanner.Text() != "ready" {
			var output strings.Builder
			fmt.Fprintln(&output, scanner.Text())
			for scanner.Scan() {
				fmt.Fprintln(&output, scanner.Text())
			}
			_ = cmd.Wait()
			t.Fatalf("child failed before barrier: %s (%v)", output.String(), scanner.Err())
		}
		children = append(children, child{cmd, stdin, scanner})
	}
	for _, c := range children {
		_, _ = io.WriteString(c.stdin, "continue\n")
		_ = c.stdin.Close()
	}
	for _, c := range children {
		var output strings.Builder
		for c.stdout.Scan() {
			fmt.Fprintln(&output, c.stdout.Text())
		}
		if err := c.cmd.Wait(); err != nil {
			t.Errorf("concurrent CLI refresh failed: %v\n%s", err, output.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("processes consumed refresh token %d times, want 1", calls.Load())
	}
}

func TestOAuthRefreshLockCancellation(t *testing.T) {
	auth, calls := rotatingOAuthSession(t)
	unlock, err := cloudaccess.AcquireAuthRefreshLock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := cloudaccess.EnsureCloudAccessToken(ctx, auth); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected cancellable lock wait, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("cancelled waiter contacted token endpoint")
	}
	certCtx, cancelCert := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelCert()
	if err := refreshCerts(certCtx, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("certificate refresh must share the token-family lock: %v", err)
	}
}

func TestOAuthRefreshRejectsRemovedSession(t *testing.T) {
	auth, calls := rotatingOAuthSession(t)
	if err := config.Save(&config.Config{}); err != nil {
		t.Fatal(err)
	}
	if err := cloudaccess.EnsureCloudAccessToken(context.Background(), auth); err == nil || !strings.Contains(err.Error(), "no longer present") {
		t.Fatalf("missing session error = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("removed session attempted a refresh")
	}
}

func TestOAuthRefreshPersistsOnlySelectedSession(t *testing.T) {
	for _, different := range []string{"dashboard", "tenant", "issuer"} {
		t.Run(different, func(t *testing.T) {
			auth, calls := rotatingOAuthSession(t)
			other := *auth
			switch different {
			case "dashboard":
				other.CloudDashboard = "https://other.example"
			case "tenant":
				other.Certificates = []config.CertificateInfo{{PrincipalURI: "spiffe://wendy.sh/tenant/" + testOperatorTenant + "/operator/test"}}
			case "issuer":
				other.OAuthIssuer = "https://other.example/realm"
			}
			if err := config.Save(&config.Config{Auth: []config.AuthConfig{other, *auth}}); err != nil {
				t.Fatal(err)
			}
			if err := cloudaccess.EnsureCloudAccessToken(context.Background(), auth); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || cfg.Auth[0].RefreshToken != "refresh-1" || cfg.Auth[1].RefreshToken != "refresh-2" {
				t.Fatal("refresh changed another session or lost the selected session's token")
			}
		})
	}
}

func TestOAuthCheckpointSerializesWithConfigUpdateAcrossProcesses(t *testing.T) {
	t.Setenv("WENDY_SECRET_STORE", "file")
	auth := &config.AuthConfig{CloudGRPC: "cloud.example:443", OAuthIssuer: "https://auth.example", RefreshToken: "consumed"}
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	dir, err := config.ConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestOAuthRefreshProcessHelper$")
	cmd.Env = append(os.Environ(), "WENDY_OAUTH_REFRESH_TEST_CHILD=config-update", "WENDY_OAUTH_REFRESH_TEST_CONFIG_DIR="+dir)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatalf("config writer did not reach locked snapshot: %q (%v)", scanner.Text(), scanner.Err())
	}
	unlock, err := cloudaccess.AcquireAuthRefreshLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	completed := make(chan error, 1)
	go func() { completed <- persistRotatedOAuthToken(auth, "successor") }()
	var checkpointErr error
	bypassed := false
	select {
	case checkpointErr = <-completed:
		bypassed = true
	case <-time.After(100 * time.Millisecond):
	}
	// Let the writer save its old-token snapshot. The checkpoint must follow
	// that save under config.lock, preserving both the token and device choice.
	if _, err := io.WriteString(stdin, "save\n"); err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	var output strings.Builder
	for scanner.Scan() {
		fmt.Fprintln(&output, scanner.Text())
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("config writer failed: %v\n%s", err, output.String())
	}
	if !bypassed {
		select {
		case checkpointErr = <-completed:
		case <-ctx.Done():
			t.Fatal("checkpoint did not finish after config writer released its lock")
		}
	}
	if checkpointErr != nil {
		t.Fatal(checkpointErr)
	}
	if bypassed {
		t.Error("token checkpoint bypassed another process's config.lock")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth[0].RefreshToken != "successor" {
		t.Error("config writer restored a consumed refresh token")
	}
	if cfg.DefaultBuildHost != "chosen-during-checkpoint" {
		t.Error("checkpoint discarded the concurrent device choice")
	}
}

// Auth never accepts a refused refresh token again. Presenting it twice, from
// this process or a later one, is the retry storm wendy-auth saw.
func TestRefusedRefreshTokenIsNeverPresentedAgain(t *testing.T) {
	auth, calls := rotatingOAuthSession(t)
	auth.RefreshToken = "refused-1" // the fake Auth refuses every other token
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*auth}})
	ctx := context.Background()
	for i := range 3 {
		err := checkRefreshedCloudContext(ctx, auth)
		if !cloudaccess.IsOIDCSignInRefused(err) || !strings.Contains(err.Error(), "wendy auth login") {
			t.Fatalf("attempt %d: err = %v, want a sign-in-again refusal", i, err)
		}
	}
	// A later process has no memory of the refusal; only the saved session does.
	cloudaccess.RefreshGate.Lock()
	clear(cloudaccess.RefreshGate.Refused)
	clear(cloudaccess.RefreshGate.Retry)
	cloudaccess.RefreshGate.Unlock()
	if err := checkRefreshedCloudContext(ctx, auth); !cloudaccess.IsOIDCSignInRefused(err) {
		t.Fatalf("new process: err = %v, want a sign-in-again refusal", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("refused refresh token presented %d times, want 1", calls.Load())
	}
	if dialfailure.Describe(errors.New("x")).Remedy == dialfailure.Describe(fmt.Errorf("w: %w", cloudaccess.SignInRefused(cloudaccess.ErrInvalidGrant))).Remedy {
		t.Fatal("the app is not told to sign in again")
	}
}

// A refusal of an old token must not touch a newer session that a login saved
// meanwhile without the auth-refresh lock.
func TestRefusedRefreshTokenLeavesNewerSessionAlone(t *testing.T) {
	auth, _ := rotatingOAuthSession(t)
	stale := *auth
	stale.RefreshToken = "refused-1"
	newer := *auth
	newer.RefreshToken, newer.APIKey = "fresh-b", "api-b"
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{newer}})
	meta := &cloudaccess.OIDCProviderMetadata{Issuer: auth.OAuthIssuer, TokenEndpoint: auth.OAuthIssuer + "/token"}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(auth.DPoPPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cloudaccess.RefreshOIDCToken(context.Background(), key, meta, &stale, "wendy-cli", "refused-1", ""); !cloudaccess.IsOIDCSignInRefused(err) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Auth[0]
	if token, _ := got.OAuthRefreshToken(); token != "fresh-b" {
		t.Fatalf("newer session's refresh token = %q, want fresh-b", token)
	}
	if apiKey, _ := got.BearerToken(); apiKey != "api-b" {
		t.Fatalf("newer session's access token = %q, want api-b", apiKey)
	}
}

// 429 and 5xx wait as Auth asks; the token stays saved. A transport error is
// not gated: the next command contacts Auth at once.
func TestRefreshBackoffOnlyWhenAuthIsBusy(t *testing.T) {
	t.Setenv("WENDY_SECRET_STORE", "file")
	var busy, dropped atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/drop" {
			dropped.Add(1)
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		busy.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	saved := &config.AuthConfig{CloudGRPC: "cloud.example:443", OAuthIssuer: server.URL, RefreshToken: "busy-1"}
	seedConfig(t, &config.Config{Auth: []config.AuthConfig{*saved}})
	for _, tc := range []struct {
		path  string
		calls *atomic.Int32
		want  int32
	}{{"/token", &busy, 1}, {"/drop", &dropped, 3}} {
		meta := &cloudaccess.OIDCProviderMetadata{Issuer: server.URL, TokenEndpoint: server.URL + tc.path}
		for range 3 {
			_, err := cloudaccess.RefreshOIDCToken(context.Background(), testKey(t), meta, saved, "wendy-cli", "busy-1", "")
			if err == nil || cloudaccess.IsOIDCSignInRefused(err) {
				t.Fatalf("%s: err = %v, want a retryable failure", tc.path, err)
			}
		}
		if got := tc.calls.Load(); got != tc.want {
			t.Fatalf("%s: Auth contacted %d times, want %d", tc.path, got, tc.want)
		}
	}
	cloudaccess.RefreshGate.Lock()
	wait := time.Until(cloudaccess.RefreshGate.Retry[server.URL+"/token busy-1"].At)
	cloudaccess.RefreshGate.Unlock()
	if wait < 100*time.Second {
		t.Fatalf("Retry-After: 120 not honoured, waiting %s", wait)
	}
	if saved.RefreshToken != "busy-1" {
		t.Fatal("a retryable failure removed the refresh token")
	}
}
