package commands

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/shared/atomicfile"
	"github.com/wendylabsinc/wendy/go/internal/shared/config"
	"github.com/wendylabsinc/wendy/go/internal/shared/flock"
	"github.com/wendylabsinc/wendy/go/internal/shared/registrycrypto"
	cloudpb "github.com/wendylabsinc/wendy/go/proto/gen/cloudpb/v2"
)

func lockLTEHistory() (string, func(), error) {
	dir, err := config.ConfigDir()
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "lte-reports.json")
	release, err := flock.Acquire(path+".lock", 5*time.Second)
	return path, release, err
}

func clearLTEHistory() error {
	path, release, err := lockLTEHistory()
	if err != nil {
		return err
	}
	defer release()
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func readLTEStatus(auth *config.AuthConfig, device string, anchors []*x509.Certificate, resp *cloudpb.GetLteModemResponse) (*registrycrypto.LTEStatus, error) {
	return withLTEHistory(auth, device, resp, func(kept map[string]registrycrypto.LTEKept) (*registrycrypto.LTEStatus, error) {
		return registrycrypto.ReadLTEStatus(resp, anchors, device, auth.Certificates[0].TenantUUID(), kept)
	})
}

// Fetch from Cloud before taking the lock. Compare against the latest saved
// sequence and persist the result under one lock, before displaying it.
func withLTEHistory[T any](auth *config.AuthConfig, device string, resp *cloudpb.GetLteModemResponse, read func(map[string]registrycrypto.LTEKept) (T, error)) (T, error) {
	if resp.GetReport() == nil {
		return read(nil)
	}
	var zero T
	cert := auth.Certificates[0]
	path, release, err := lockLTEHistory()
	if err != nil {
		return zero, err
	}
	defer release()

	// Logout removes the credentials before clearing history under this lock.
	// A late Cloud response must not recreate a signed-out operator's history.
	cfg, err := config.Load()
	if err != nil {
		return zero, err
	}
	if !slices.ContainsFunc(cfg.Auth, func(a config.AuthConfig) bool {
		return a.CloudGRPC == auth.CloudGRPC && a.OAuthIssuer == auth.OAuthIssuer &&
			len(a.Certificates) > 0 && a.Certificates[0].PrincipalURI == cert.PrincipalURI
	}) {
		return zero, errors.New("LTE status session is no longer signed in")
	}

	history := make(map[string]map[string]registrycrypto.LTEKept)
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &history); err != nil || history == nil {
			return zero, fmt.Errorf("invalid LTE report history in %s", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}

	// Both principals include the tenant. Certificate renewals preserve the key.
	key := fmt.Sprintf("%q/%q/%q/%q", auth.CloudGRPC, auth.OAuthIssuer, cert.PrincipalURI, device)
	kept, ok := history[key]
	if !ok {
		kept = make(map[string]registrycrypto.LTEKept)
		history[key] = kept
	} else if kept == nil {
		return zero, fmt.Errorf("invalid LTE report history in %s", path)
	}
	for id, entry := range kept {
		digest, err := hex.DecodeString(entry.PayloadSHA256)
		if entry.IntentID != id || entry.Sequence == 0 || err != nil || len(digest) != sha256.Size {
			return zero, fmt.Errorf("invalid LTE report history in %s", path)
		}
	}
	result, err := read(kept)
	if err != nil {
		return result, err
	}
	updated, err := json.Marshal(history)
	if err != nil {
		return result, err
	}
	if !bytes.Equal(data, updated) {
		if err := atomicfile.Write(path, updated, 0600); err != nil {
			return result, fmt.Errorf("saving LTE report history: %w", err)
		}
	}
	return result, nil
}
