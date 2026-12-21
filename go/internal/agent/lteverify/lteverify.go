// Package lteverify verifies, offline, a Sigstore bundle that pki-core's
// wendy-lte-service-ec signer produced over an LTE service artifact (WDY-4690).
// It uses sigstore-go's verifier as pki-core's own conformance test does (C13 in
// pki-core cmd/pkicore/codesign_compat_ca_test.go): a SHA-384 message
// signature, at least one signed RFC 3161 timestamp, and the signer's exact
// identity. The caller supplies the trusted root; nothing is fetched.
package lteverify

import (
	"crypto/sha512"
	"errors"
	"fmt"

	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const (
	// Issuer is the Fulcio issuer (V2) extension pki-core writes on every
	// code-signing leaf (pki-core internal/config SigstoreIssuerURI).
	Issuer = "https://pki.wendy.sh"
	// SignerURI is the SPIFFE URI SAN of the system tenant's ECDSA
	// wendy-lte-service signer: spiffeid.BuildTenantURI(tenant.System,
	// "signer", "wendy-lte-service"+PlatformECSignerSuffix) in pki-core.
	SignerURI = "spiffe://wendy.sh/tenant/00000000-0000-0000-0000-000000000000/signer/wendy-lte-service-ec"
)

// Verify reports whether bundleJSON is a valid signature by SignerURI over
// artifact, chaining to trustedRootJSON (an ECDSA trusted_root.json) at the
// time of a signed timestamp from a timestamping authority in that root. Any
// missing or invalid input is an error.
func Verify(trustedRootJSON, artifact, bundleJSON []byte) error {
	if len(artifact) == 0 {
		return errors.New("lteverify: no artifact")
	}
	tr, err := root.NewTrustedRootFromJSON(trustedRootJSON)
	if err != nil {
		return fmt.Errorf("lteverify: trusted root: %w", err)
	}
	b := &sgbundle.Bundle{}
	if err := b.UnmarshalJSON(bundleJSON); err != nil {
		return fmt.Errorf("lteverify: bundle: %w", err)
	}
	if alg := b.GetMessageSignature().GetMessageDigest().GetAlgorithm(); alg != protocommon.HashAlgorithm_SHA2_384 {
		return fmt.Errorf("lteverify: bundle message digest is %v, want SHA2_384", alg)
	}
	v, err := verify.NewVerifier(tr, verify.WithSignedTimestamps(1))
	if err != nil {
		return fmt.Errorf("lteverify: verifier: %w", err)
	}
	id, err := verify.NewShortCertificateIdentity(Issuer, "", SignerURI, "")
	if err != nil {
		return fmt.Errorf("lteverify: identity: %w", err)
	}
	digest := sha512.Sum384(artifact)
	if _, err := v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha384", digest[:]), verify.WithCertificateIdentity(id))); err != nil {
		return fmt.Errorf("lteverify: %w", err)
	}
	return nil
}
