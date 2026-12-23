# RFC: Help an enrolled device recover connectivity without sharing Wi-Fi passwords

**Status: design for review only.** This does not introduce a command, entitlement,
configuration field, wire message, credential exchange, or deployed feature.

## Outcome

An enrolled WendyOS or Wendy Lite device that has lost its independent Internet
connection should be able to ask an opted-in, nearby Wendy Net peer for help,
including over Bluetooth on supported hardware. It should reach its management
or enrollment-recovery service without the owner having to discover and type a
shared Wi-Fi password again. Recovering a route and joining an infrastructure
Wi-Fi network are separate outcomes: this RFC prioritizes the former, without
copying the donor's saved network credentials.

## Starting point in the current product

- [Wendy Net Internet sharing](../internal/cli/assets/docs/wendy-net/internet-sharing.mdx)
  already offers a healthy independent uplink and authenticated, leased access
  through a gateway. [Sharing and roaming](../internal/cli/assets/docs/guides/wendy-net.mdx)
  are independent opt-ins; peer participation alone does not grant Internet
  access. A donor cannot offer an uplink it is borrowing.
- [Bluetooth transport](../internal/cli/assets/docs/wendy-net/bluetooth.mdx) and
  [peer identity](../internal/cli/assets/docs/wendy-net/how-it-works.mdx) describe
  enrolled same-organization mutual TLS and signed manifests. Radio announcements
  and service descriptions are discovery hints, not permission to provision a network.
- [WendyOS Wi-Fi setup](../internal/cli/assets/docs/device/connecting-to-wifi.mdx)
  is operator-driven. [Wi-Fi mutations](../internal/agent/interceptor/access_table.go)
  are operator RPCs, not ordinary device-peer authority. Preserve that boundary.
- [Wendy Lite enrollment](../internal/cli/assets/docs/cli/lite-enrollment.md)
  currently requires USB and a working Wi-Fi connection before Cloud enrollment.
  A previously enrolled board that loses Wi-Fi is not the same as a factory
  board or a board whose enrollment is pending. Carrier and Internet-sharing
  support vary by Lite profile; do not assume every Lite board can roam or donate.

## Proposed experience

1. An administrator may explicitly enable connectivity assistance on a donor,
   for a selected local uplink/network policy, approved recipient identities,
   and a bounded validity period. Default off. Selecting a network is a local
   administrative choice, not disclosure of its name or credentials. Existing
   broad Internet-sharing settings are not automatically changed by this proposal.
2. A supported recipient with no healthy independent uplink may explicitly request
   assistance. Discovery advertises only an assistance capability/availability
   hint; no SSID, BSSID, saved profile list, password, credential reference,
   request-specific recipient identifiers, or request details in public advertisements or gossip.
   A hint must never grant access or cause a configuration change.
3. The donor checks the recipient's verified enrolled identity, current tenant,
   specific authorization, recipient intent, applicable uplink policy, current
   validity and revocation evidence, request freshness, and supported capabilities.
   Same tenant alone is insufficient. A validated request is not permission to
   invoke operator Wi-Fi RPCs. Rate-limit denied or repeated requests, and give
   a non-sensitive reason/status to the authorized operator.
4. If all checks pass, use the existing authenticated gateway lease for temporary
   connectivity, **only** if its admission can enforce the recipient-specific
   policy. Establish that enforcement in a separately reviewed implementation
   before enabling any new behavior; do not silently enable a tenant-wide uplink
   or alter unrelated routes, profiles, or device settings. Prefer a working
   independent uplink and end assistance when it returns, policy is withdrawn,
   the donor uplink changes or fails, or the lease expires. Do not redistribute
   another device's shared connection.
5. If the recipient must associate directly with infrastructure Wi-Fi, leave
   credential issuance to the network administrator and an approved OS/platform
   provisioning mechanism. Prefer a revocable per-device credential supplied
   directly by the network authority over copying a shared password from a peer.
   Any future provisioning capability involving credential material requires
   separate security/PKI review and explicit operator approval for the specific
   recipient and network, with recipient-bound, authenticated protected delivery,
   bounded validity, revocation and audit. No peer extraction, saved-profile
   export, reusable password forwarding, credential broadcast, or background
   redistribution is part of this RFC. If managed provisioning is unavailable,
   use the existing explicit operator-mediated Wi-Fi setup.

## Offline trust and platform limits

The existing [Wendy Net transport identity contract](../internal/agent/localmesh/README.md)
uses verified enrollment principals, not discovery identifiers or a Cloud asset
record alone. It also documents a boot-clock recovery policy and that its current
revocation check does not query a dynamic Cloud revocation service. Do not treat
that baseline or a stale cached allow decision as sufficient authorization for
new connectivity assistance. Require a reviewed, currently valid authority/policy
and revocation/freshness proof for this operation. If time, identity, issuer,
revocation evidence or recipient policy cannot be verified offline, fail closed
and offer manual provisioning. Never use an unenrolled or partially provisioned
identity, skip certificate checks, weaken operator restrictions, or increase
trust solely because the boards are physically near each other.

For WendyOS, begin with a supported already-enrolled device and an opted-in
independent gateway. For Wendy Lite, verify the specific firmware/profile's
existing authenticated carrier, enrollment identity, ability to obtain connectivity
and resource bounds before eligibility. An unsupported profile is reported as
unsupported; a factory board still uses the documented USB/operator enrollment
path. No firmware, radio mode, or network change is made automatically to qualify
an otherwise unsupported recipient.

## Security boundaries and acceptance

The [threat model](../../security/THREAT_MODEL.md) explicitly includes a compromised
same-tenant device and a radio-range attacker; proximity, tenant membership or an
advertised name cannot replace authorization. No donor infrastructure Wi-Fi identifiers or credential
material from this feature may appear in discovery, manifests, telemetry, audit, crash reports,
request/error diagnostics or intermediaries. Retain only authorized, minimal
assistance decision/lease audit metadata with expiry; no assistance records may
become a credential store. A withdrawal must prevent new grants and retire the
active assistance authorization; prove actual connectivity rather than relying on
an advertisement alone. Existing operator Wi-Fi configuration remains unchanged.

The companion [synthetic eligibility cases](wendy-net-connectivity-assistance-cases.json)
are a specification fixture, not runtime tests. They cover default-off, explicit
consent, donor network policy, unsupported profiles, identity and tenant checks,
revocation/clock uncertainty, stale/replayed requests, invalid uplinks, and
manual fallback. Before a production implementation, require transport-level
and policy-negative tests on WendyOS and supported Lite profiles using fabricated
non-secret inputs only: denied peers never gain egress; replay cannot extend a
lease; revocation and donor disable retire access; an independently healthy
uplink wins; logs and packet captures contain no credential/SSID material. Test
actual availability from the recipient over supported carriers in a controlled
non-production network, and verify an unsupported board does not alter its
configuration. Credential issuance (if ever separately proposed) needs its own
security review and tests; no credential transfer is exercised here.

## Open design questions

- Should the first version only surface an assistance request to an operator,
  or extend existing gateway admission with an explicit recipient allowlist?
- What authority and freshness contract can both WendyOS and supported Lite
  profiles verify offline? Until resolved, unknown evidence remains a denial.
- Which Lite profiles support a bounded, authenticated gateway lease without
  changing their resource or radio configuration, and how should unsupported
  profiles surface the operator fallback?

No network-sharing default is changed; no secret-handling mechanism is specified.
