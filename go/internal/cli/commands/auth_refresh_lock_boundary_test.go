package commands

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/certs"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Model the real best-effort proof fetch taking three of its five allowed
// seconds. A Cloud token initially just outside the freshness margin crosses
// it before registry registration, which must acquire auth-refresh.lock itself.
func delayCertificateProofAcrossTokenMargin(t *testing.T) {
	t.Helper()
	old := cacheOIDCCertificateTimeProofFn
	cacheOIDCCertificateTimeProofFn = func(ctx context.Context) {
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
	}
	t.Cleanup(func() { cacheOIDCCertificateTimeProofFn = old })
}

func assertRegisteredKeyAndLatestTokens(t *testing.T, auth *config.AuthConfig, directory *keyDirectory) {
	t.Helper()
	if auth.RefreshToken != "refresh-3" || !oauthAccessTokenFreshFor(auth, 90*time.Second) {
		t.Fatal("post-unlock access-token rotation was overwritten by a stale session save")
	}
	if auth.RegistryPrivateKey == "" || auth.RegistryKeyID == "" || directory.calls != 1 {
		t.Fatalf("registry key was not persisted and registered: calls=%d", directory.calls)
	}
	key, err := sessionRegistryKey(auth)
	if err != nil {
		t.Fatal(err)
	}
	var req cloudpb.RegisterEncryptionKeyRequest
	if err := proto.Unmarshal(directory.got.GetPayload(), &req); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key.PublicKey().Bytes(), req.GetPublicKey()) || auth.RegistryKeyID != registrycrypto.KeyID(req.GetPublicKey()) {
		t.Fatal("persisted private key does not match the key registered with Cloud")
	}
}

func TestCertificateRegistrationCrossesFreshnessMarginWithoutRelocking(t *testing.T) {
	for _, mode := range []string{"explicit", "automatic", "expired connection"} {
		t.Run(mode, func(t *testing.T) {
			auth, tokens, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
			directory := &keyDirectory{}
			auth.CloudGRPC = serveKeyDirectory(t, directory)
			auth.OAuthExpiresAt = time.Now().Add(92 * time.Second).UTC().Format(time.RFC3339)
			if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{*auth}}); err != nil {
				t.Fatal(err)
			}
			delayCertificateProofAcrossTokenMargin(t)
			old := cacheOIDCCertificateTimeProofFn
			cacheOIDCCertificateTimeProofFn = func(ctx context.Context) {
				if tokens.Load() != 1 {
					t.Error("fixture did not preserve the initially fresh Cloud token")
				}
				old(ctx)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			var err error
			switch mode {
			case "explicit":
				err = refreshCerts(ctx, false)
			case "automatic":
				err = prepareDefaultCloudCertificate(ctx, auth)
			case "expired connection":
				err = renewExpiredLogin(ctx, &expiredLogin{context: auth.Name, tenant: auth.Certificates[0].TenantUUID()})
			}
			if err != nil {
				t.Fatal(err)
			}
			if ctx.Err() != nil {
				t.Fatalf("renewal exhausted its deadline: %v", ctx.Err())
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			assertRegisteredKeyAndLatestTokens(t, &cfg.Auth[0], directory)
		})
	}
}

func TestRefreshAllSavesBeforePostUnlockRegistryTokenRefresh(t *testing.T) {
	first, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	second, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	first.Name, second.Name = "first", "second"
	directories := []*keyDirectory{{}, {}}
	first.CloudGRPC = serveKeyDirectory(t, directories[0])
	second.CloudGRPC = serveKeyDirectory(t, directories[1])
	first.OAuthExpiresAt = time.Now().Add(92 * time.Second).UTC().Format(time.RFC3339)
	second.OAuthExpiresAt = first.OAuthExpiresAt
	if err := config.Save(&config.Config{CurrentContext: first.Name, Auth: []config.AuthConfig{*first, *second}}); err != nil {
		t.Fatal(err)
	}
	delayCertificateProofAcrossTokenMargin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := refreshCerts(ctx, true); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Auth {
		assertRegisteredKeyAndLatestTokens(t, &cfg.Auth[i], directories[i])
	}
}

func TestRefreshAllRegistersSuccessfulContextAfterOtherContextFails(t *testing.T) {
	good, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	bad, _, _ := reissueTestSession(t, 403, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	good.Name, bad.Name = "good", "bad"
	directory := &keyDirectory{}
	good.CloudGRPC = serveKeyDirectory(t, directory)
	good.OAuthExpiresAt = time.Now().Add(92 * time.Second).UTC().Format(time.RFC3339)
	if err := config.Save(&config.Config{CurrentContext: good.Name, Auth: []config.AuthConfig{*good, *bad}}); err != nil {
		t.Fatal(err)
	}
	delayCertificateProofAcrossTokenMargin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if err := refreshCerts(ctx, true); err == nil {
		t.Fatal("failed context was hidden")
	}
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	assertRegisteredKeyAndLatestTokens(t, &cfg.Auth[0], directory)
	if cfg.Auth[1].RefreshToken != "refresh-2" || cfg.Auth[1].RegistryKeyID != "" {
		t.Fatal("failed context lost successor or registered a key")
	}
}

func TestCancelledRenewalDoesNotStartRegistryRequest(t *testing.T) {
	auth, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	directory := &keyDirectory{}
	auth.CloudGRPC = serveKeyDirectory(t, directory)
	if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := cacheOIDCCertificateTimeProofFn
	cacheOIDCCertificateTimeProofFn = func(context.Context) { cancel() }
	t.Cleanup(func() { cacheOIDCCertificateTimeProofFn = old })
	if err := refreshCerts(ctx, false); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if directory.calls != 0 {
		t.Fatal("registration started after caller cancelled")
	}
	lockctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	unlock, err := acquireAuthRefreshLock(lockctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

type cancellingKeyDirectory struct {
	*keyDirectory
	cancel context.CancelFunc
}

func (d *cancellingKeyDirectory) RegisterUserEncryptionKey(ctx context.Context, req *cloudpb.SignedRequest) (*cloudpb.RegisterEncryptionKeyResponse, error) {
	response, err := d.keyDirectory.RegisterUserEncryptionKey(ctx, req)
	d.cancel() // Registration reached Cloud; acknowledgement races cancellation.
	return response, err
}

func TestRegistryCancellationPreservesGeneratedPrivateKey(t *testing.T) {
	auth, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
	makeRegistryFixtureCertificateCurrent(t, auth)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	directory := &cancellingKeyDirectory{keyDirectory: &keyDirectory{}, cancel: cancel}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	cloudpb.RegisterKeyDirectoryServiceServer(server, directory)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	auth.CloudGRPC = listener.Addr().String()
	if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{*auth}}); err != nil {
		t.Fatal(err)
	}
	retryRegistryKeyContext(ctx, auth)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if directory.calls != 1 || cfg.Auth[0].RegistryPrivateKey == "" {
		t.Fatal("cancellation lost the private key for the remote registration")
	}
	key, err := sessionRegistryKey(&cfg.Auth[0])
	if err != nil {
		t.Fatal(err)
	}
	var req cloudpb.RegisterEncryptionKeyRequest
	if err := proto.Unmarshal(directory.got.GetPayload(), &req); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(key.PublicKey().Bytes(), req.GetPublicKey()) {
		t.Fatal("saved private key differs from the remotely registered key")
	}
}

type mutatingKeyDirectory struct {
	*keyDirectory
	afterRegistration func() error
}

func (d *mutatingKeyDirectory) RegisterUserEncryptionKey(ctx context.Context, req *cloudpb.SignedRequest) (*cloudpb.RegisterEncryptionKeyResponse, error) {
	response, err := d.keyDirectory.RegisterUserEncryptionKey(ctx, req)
	if err == nil {
		err = d.afterRegistration()
	}
	return response, err
}

func TestPostRenewalRegistryWriteDoesNotOverwriteReplacementSessionOrKey(t *testing.T) {
	for _, change := range []string{"different operator", "new login key", "registry rotation", "same-key certificate renewal"} {
		t.Run(change, func(t *testing.T) {
			auth, _, _ := reissueTestSession(t, 200, testOperatorTenant, time.Now(), time.Now().Add(time.Hour))
			makeRegistryFixtureCertificateCurrent(t, auth)
			directory := &mutatingKeyDirectory{keyDirectory: &keyDirectory{}}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer()
			cloudpb.RegisterKeyDirectoryServiceServer(server, directory)
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			auth.CloudGRPC = listener.Addr().String()
			if err := config.Save(&config.Config{CurrentContext: auth.Name, Auth: []config.AuthConfig{*auth}}); err != nil {
				t.Fatal(err)
			}
			replacement := *auth
			replacement.APIKey, replacement.RefreshToken = "replacement-access", "replacement-refresh"
			keyPEM, err := auth.OAuthDPoPKey()
			if err != nil {
				t.Fatal(err)
			}
			if change == "new login key" {
				keyPEM, err = certs.GenerateMLDSAKeyPair()
				if err != nil {
					t.Fatal(err)
				}
				replacement.DPoPPrivateKey = keyPEM
			}
			key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
			if err != nil {
				t.Fatal(err)
			}
			subject := testOperatorSubject
			if change == "different operator" {
				subject = "different-operator"
			}
			replacement.Certificates = []config.CertificateInfo{{
				PemCertificate: reissueTestLeaf(t, key, testOperatorTenant, subject, time.Now(), time.Now().Add(2*time.Hour)),
				PrincipalURI:   "spiffe://wendy.sh/tenant/" + testOperatorTenant + "/operator/" + subject,
			}}
			if change == "registry rotation" {
				generated, err := sessionRegistryKey(&replacement)
				if err != nil {
					t.Fatal(err)
				}
				replacement.RegistryKeyID = registrycrypto.KeyID(generated.PublicKey().Bytes())
			}
			expectedKey, err := replacement.RegistryKey()
			if err != nil {
				t.Fatal(err)
			}
			expectedID := replacement.RegistryKeyID
			directory.afterRegistration = func() error {
				return config.Update(func(cfg *config.Config) (bool, error) {
					cfg.Auth[0] = replacement
					return true, nil
				})
			}
			retryRegistryKeyContext(context.Background(), auth)
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			saved := &cfg.Auth[0]
			if saved.APIKey != "replacement-access" || saved.RefreshToken != "replacement-refresh" || saved.Certificates[0].PemCertificate != replacement.Certificates[0].PemCertificate {
				t.Fatal("registration overwrote newer credentials or certificate")
			}
			gotKey, err := saved.RegistryKey()
			if err != nil {
				t.Fatal(err)
			}
			if change != "same-key certificate renewal" {
				if gotKey != expectedKey || saved.RegistryKeyID != expectedID {
					t.Fatal("registration overwrote replacement login or rotated registry key")
				}
			} else {
				if gotKey == "" || saved.RegistryKeyID == "" {
					t.Fatal("same-key certificate renewal incorrectly blocked registration persistence")
				}
				generated, err := sessionRegistryKey(saved)
				if err != nil {
					t.Fatal(err)
				}
				var req cloudpb.RegisterEncryptionKeyRequest
				if err := proto.Unmarshal(directory.got.GetPayload(), &req); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(generated.PublicKey().Bytes(), req.GetPublicKey()) {
					t.Fatal("saved registry key does not match remote registration")
				}
			}
		})
	}
}

func makeRegistryFixtureCertificateCurrent(t *testing.T, auth *config.AuthConfig) {
	t.Helper()
	keyPEM, err := auth.OAuthDPoPKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := certs.ParseSigningPrivateKeyPEM([]byte(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	auth.Certificates[0].PemPrivateKey = keyPEM
	auth.Certificates[0].PemCertificate = reissueTestLeaf(t, key, testOperatorTenant, testOperatorSubject, time.Now(), time.Now().Add(time.Hour))
}
