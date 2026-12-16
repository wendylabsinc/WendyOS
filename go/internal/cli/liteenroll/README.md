Lite enrollment checks CA bundle compatibility before reserving a Cloud asset or
minting its enrollment credential. Firmware defaults to Mbed TLS and accepts
RSA/ECDSA certificate algorithms. Firmware built with `CONFIG_WENDY_PKI_WOLFSSL=y`
also advertises ML-DSA-44/65/87 certificate verification. The CLI permits those
algorithms only after the selected board explicitly reports that capability.
Older firmware and an absent or false capability select the P-256 device chain.
The CLI sends `chain_algorithm=ECDSA_P256` and `X-Wendy-Lite-Anchor: issued` to EST
CA discovery and binds the same choice into the operator-signed enrollment request.
The authenticated discovery response must confirm `X-Wendy-Chain-Algorithm: ECDSA_P256`
and hold only the tenant's Lite Device CA: P-256, pathLen 0, signed with ECDSA-SHA256
by `<tenant> Lite Parent CA`. The CLI refuses a self-signed Lite CA. PKI issues the Class C token
for that tenant's separate P-256 device authority. ML-DSA-capable firmware retains
the normal device authority. The device continues to generate its P-256 key and
redeem the token itself; no firmware protocol change is needed.

This requires PKI support for the chain selector and broker support for the new
device authority. Older PKI deployments that return ML-DSA roots still fail before
an asset is reserved. Explicit root files and firmware-pinned roots preserve the
configured issuer instead of selecting a new authority. Firmware compatibility
checks still apply to supplied files.

Both discovered and explicit trust bundles use the negotiated compatibility
profile. Each profile still checks PEM syntax, CA status, validity, size and
certificate algorithms. ML-DSA support does not permit Ed25519 or DSA. Failed
validation leaves configuration unchanged. The fresh enrollment challenge is
checked again before minting in case the board's capabilities changed. The board
still verifies the complete issued certificate chain.

For Cloud relay, LAN and BLE connections, the CLI loads the tenant's Lite Device
CA chain (`cacerts?chain_algorithm=ECDSA_P256&full_chain=true`) in the
background, starting before dialing. Only a matching P-256 device certificate
whose issuer is absent from the session bundle waits for it; a board under the
session CA never waits on PKI. It is used only for a matching P-256 device
certificate whose issuer is absent from the operator session's trust bundle.
That chain is public CA material and only supplies intermediates: the device
certificate must chain through the ML-DSA-signed Lite Device CA to the operator
session's trust bundle. Fetched and peer-supplied certificates never become
trust anchors. The chain is cached per PKI endpoint and tenant for 15 minutes,
a failed fetch for 30 seconds, and concurrent connects share one in-flight
fetch. A failed fetch refuses only devices issued by the Lite Device CA.
