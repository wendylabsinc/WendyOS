# Postbox platform roots

These certificates are provisioned with the Agent build, as required by
[AAA §5.4](https://linear.app/wendylabsinc/document/aaa-contract-authentication-authorization-accounting-v025-dff5a8351650).
The device's verified enrollment path selects one root for checkpoint and
timestamp verification. Its tenant Intermediate anchors operator verification.

The PKI [CreateCustomerCA implementation](https://github.com/wendylabsinc/pki-core/blob/6e5aaeed88197c88813ff5b9a2e8c030f4a9a47f/internal/ca/lifecycle.go#L436)
issues the tenant Intermediate with pathLen 1, and its Device Identity and
Operator Authority children with pathLen 0. The
[platform hierarchy](https://github.com/wendylabsinc/saasdocs/blob/65e202b60ea66ad094784c20c75643cc79373249/pki/overview/tenancy.md#system-tenant-vs-customer-tenants)
places the tenant Intermediate directly under the platform Customer
Intermediate (pathLen 2), which chains to the Root. PKI's role identifiers
are database fields. The Agent checks the verified path length and the
signed CA constraints, without depending on customer display names.

## Verify the pins

The [Cloud bootstrap runbook, §13, Arming](https://github.com/wendylabsinc/saasdocs/blob/65e202b60ea66ad094784c20c75643cc79373249/cloud/infra/bootstrap.md#13-device-mtls-trust-root-wdy-2546-arming--rotation)
identifies two authoritative exports: pki-core's GetCAChain and its
EST cacerts response. [GetCACerts](https://github.com/wendylabsinc/pki-core/blob/6e5aaeed88197c88813ff5b9a2e8c030f4a9a47f/internal/ca/cacerts.go)
walks from the tenant's CAs to the parentless platform Root.
The pins were exported on December 1, 2026. On December 2, authenticated
HTTPS EST responses for two existing tenants in each environment returned
the same exact DER certificates.
Their self-signatures verified and both responses per environment matched
the corresponding packaged PEM byte for byte after DER conversion.

| Pin | EST host | Root certificate SHA-256 (DER) |
| --- | --- | --- |
| dev.pem | est.dev.pki.wendy.sh | 8400e9a5a5a20122b45840cb7bba358d8871e1af7bb93327dbd8e78f9e90562d |
| prod.pem | est.pki.wendy.dev | df56c68a1ab885dc124454504eeb564697e448fc88665a1b529d3baf56fdb778 |

To repeat the comparison, set `est_host` to the environment's host above,
`tenant_uuid` to an existing tenant in that environment, and `pin` to the
corresponding packaged PEM. Use an OpenSSL version with ML-DSA support.
The curl `--proto '=https'` setting restricts the permitted protocols to HTTPS
(see `curl --manual`).

```sh
curl --fail --silent --show-error --proto '=https' \
  "https://${est_host}/.well-known/est/${tenant_uuid}/cacerts" \
  -o cacerts.b64
openssl enc -d -base64 -A -in cacerts.b64 -out cacerts.der
openssl pkcs7 -inform DER -in cacerts.der -print_certs -out cacerts.pem
```

Extract the single self-issued platform Root certificate from the returned
PEM bundle into `root.pem`. Confirm its subject, CA constraints and
self-signature, then compare DER and the SHA-256 fingerprints.

```sh
openssl x509 -in root.pem -noout -subject -issuer -dates -ext basicConstraints
openssl verify -check_ss_sig -CAfile root.pem root.pem
openssl x509 -in root.pem -outform DER -out root.der
openssl x509 -in "$pin" -outform DER -out pin.der
openssl dgst -sha256 root.der pin.der
cmp root.der pin.der
```

Repeat against independently selected tenants or compare with the terminal
certificate of the device CA GetCAChain response under authorized PKI access.
Use the environment-specific PKI authority to establish the expected pin
before accepting a root change.

## Rotation and private builds

Each embedded PEM must contain exactly one self-signed CA. Private builds
using the same PKI hierarchy can package their independently provisioned
platform Root in this directory. The same five-certificate hierarchy and
CA constraints apply to private builds (Device Identity 0, tenant Intermediate
1, Customer Intermediate 2). Root additions and removals require an
authorized PKI rotation decision, review of the independently verified DER
fingerprint, updated pin tests, and distribution in a signed Agent update.
During a root transition, coordinate the signed update and device-certificate
renewal with checkpoint and TSA signer changes. Stage both authorized roots
if needed during the transition, and remove the old root in a subsequent
signed build once migration is complete. Each identity must still have
exactly one verified certificate path to a packaged root. A checkpoint or
enrollment response cannot provision a new root.

An Agent predating the packaged roots may log
`postbox held: checkpoint not verified` with an error beginning
`checkpoint signature: chain to the platform root:` when enrollment omits the
root. A signed Agent build containing the correct pin supports the existing
enrollment.

A malformed packaged root causes postbox identity loading to fail closed;
look for the Agent log message `postbox pull failed` with an error beginning
`loading postbox platform roots:`, which includes the failing filename when
available. Correct the package and distribute a signed build to recover.

Other errors in `postbox pull failed` identify an enrollment trust-path problem:

- `device certificate does not chain to a provisioned postbox platform root`:
  check the independently provisioned root and certificate validity.
- `device certificate needs an unambiguous PKI device identity path` or
  `device certificate path has unexpected PKI CA constraints`:
  verify the enrollment hierarchy against the PKI producer profile above.
  Coordinate any required certificate or signed-build changes with the PKI
  administrator.
