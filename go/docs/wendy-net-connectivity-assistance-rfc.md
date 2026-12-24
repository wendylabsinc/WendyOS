# RFC: Opt-in direct Wi-Fi provisioning with nearby Wendy Net peers

**Status: design for review only.** No configuration field, protocol, secret-handling implementation, entitlement, or deployed behavior is added by this RFC.

## Outcome

An authorized WendyOS or Wendy Lite device that needs Wi-Fi should be able to ask a nearby opted-in Wendy Net peer for help joining its **own** infrastructure Wi-Fi network. Once provisioned, the recipient associates independently and retains ordinary local control of its connection. It does not merely borrow the donor's Internet route.

The network owner explicitly authorizes a shareable provisioning profile for this purpose, including any association credential the owner chooses to share. Opting in is separate from ordinary Wendy Net participation, Internet sharing and roaming, and is off by default. It is not consent to export arbitrary saved Wi-Fi passwords.

## Reuse the current product

- [Peer identity and discovery](../internal/cli/assets/docs/wendy-net/how-it-works.mdx) and [Bluetooth transport](../internal/cli/assets/docs/wendy-net/bluetooth.mdx) are the existing Wendy Net foundations. Gossip announces provisioning availability only; it is never authorization and never carries network identifiers or credential material.
- Existing authenticated, end-to-end protected Wendy Net communication is the proposed delivery boundary for an approved provisioning profile to its exact intended recipient. Proximity or same-tenant membership alone confers no permission.
- [WendyOS Wi-Fi setup](../internal/cli/assets/docs/device/connecting-to-wifi.mdx) and the existing [operator permission boundary](../internal/agent/interceptor/access_table.go) stay intact. [Wendy Lite enrollment](../internal/cli/assets/docs/cli/lite-enrollment.md) still supplies the supported trust bootstrap/manual fallback.
- [Wendy Net Internet sharing and roaming](../internal/cli/assets/docs/guides/wendy-net.mdx) are separate features, not substitutes for direct Wi-Fi association.

## Proposed experience and boundaries

1. An authorized administrator opts in on a participating peer and explicitly approves a network-owner-authorized provisioning profile, intended recipient policy and validity. No generic saved-profile extraction, export, or background redistribution. A profile received by one peer is not automatically shareable.
2. A nearby supported recipient explicitly requests provisioning over Wendy Net. Discovery is a capability hint only: no SSID, BSSID, profile list, password, credential reference, or recipient-specific request data in gossip or broadcast discovery.
3. Before any profile may be shared, establish the recipient's verified enrolled identity, same tenant, explicit network-owner/operator authorization for that exact recipient, recipient consent, current profile policy and revocation evidence, and fresh request. Use the existing authenticated end-to-end protected channel to the intended recipient only; no new general peer authority over Wi-Fi configuration.
4. The authorized recipient uses its supported local provisioning capability to associate directly and verifies independent connectivity. Decline or return to ordinary manual setup if any gate fails. Withdrawal/revocation prevents further provisioning; network credential revocation and any already-associated connection remain subject to the network owner's policy.

## Offline trust and platform scope

Party identity, authorization, freshness and revocation must be verifiable when offline. The existing [Wendy Net identity contract](../internal/agent/localmesh/README.md) is not by itself proof of a current authorization decision. Unknown or stale evidence fails closed. A new factory, unenrolled, or partially enrolled device cannot receive a profile solely because it is nearby; use the supported trusted enrollment/manual setup path first. A future offline trust bootstrap needs separate review, not a bypass.

Begin with supported WendyOS and Wendy Lite profiles that can prove the above trust conditions and direct association. Unsupported hardware/firmware does not receive a profile and must not silently change mode or configuration. Candidate implementation, provisioning-profile custody and consent UX require security/PKI and platform owner review before enabling anything.

## Acceptance (synthetic design criteria)

Use fabricated non-secret fixtures only, on a controlled non-production network when implementation is reviewed. The [companion cases](wendy-net-connectivity-assistance-cases.json) are a policy specification, not an implementation or evidence of live behavior.

- A consenting, authorized enrolled WendyOS recipient and a supported Wendy Lite recipient each independently associate with the approved test network after provisioning; no gateway borrowing. Confirm recipient-specific local configuration and actual connectivity.
- Default off, unapproved profile/recipient, missing consent, untrusted or unenrolled identity, mismatched intended recipient, cross-tenant scope, unsupported profile, revoked/expired or offline-unknown authorization and stale/replayed requests all deny provisioning without changing recipient Wi-Fi configuration.
- No network identifiers or profile/credential material in gossip, telemetry, audit, crash reports, or diagnostics. Synthetic capture and log checks show no unauthorized disclosure; only non-sensitive decision status is reported. Withdrawal prevents later grants.
- Existing Wi-Fi operator permission, Internet-sharing, enrollment and roaming behavior remain unchanged; manual provisioning works when peer trust, policy, channel or platform capability is unavailable.

Do not infer success from discovery or a lease. No actual credential transfer or live network test has been conducted.
