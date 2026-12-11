Mesh control messages and signed artifacts use the binary CBOR protocol
documented in [netwire](../netwire/README.md). Certificates travel as raw DER.
Host configuration uses JSON.

# Wendy net peer transport and routing

The Linux router uses enrolled Wendy device certificates,
authenticated neighbour links, a Babel route engine and Wendy-owned TUNs.
Device presence travels over each neighbour's existing control channel.
It does not open a catalogue connection to every remote device.

## Explicit links and activation

Enrolled Linux agents enable Ethernet, infrastructure Wi-Fi, Bluetooth,
Wi-Fi Aware and Lite USB discovery on fresh installations. The Agent reads
`local-mesh-v2.json` and its all-off marker (`.disabled`) before checking
`local-mesh.json` and its marker. A saved configuration must explicitly enable
Lite USB discovery. In the agent configuration directory
(`/etc/wendy-agent` by default), both files must be regular and belong to the
agent's effective user (root for the system service). The directory must have
the same owner. Group and other write permissions are forbidden, and reads are
bounded to 64 KiB.

For a chosen test topology, configure both ends of each edge:

```json
{
  "listen": "0.0.0.0:43020",
  "peers": [
    {"device": "2b1c0000-0000-4000-8000-000000000460", "address": "192.0.2.60:43020"}
  ]
}
```

Configured peers and discovered candidates are eligible regardless of UUID
ordering. The listener checks the configured peer list, where applicable, and
mutual TLS pins the full peer principal. The unauthenticated TCP preface is an
identity hint, never authorization. The framed TCP carrier simulates graph
topologies; automatically discovered LAN, NAN and BLE have their own providers.

Ethernet and infrastructure Wi-Fi advertise and scan `_wendy-net._udp`
(`protocol=quic-v1`, UDP 43023) and `_wendy-net._tcp` (`protocol=tls-v1`, TCP
43024). WendyOS peers prefer QUIC; native TLS discovery dials Lite peers through
the same ordinary peer protocol. Both advertisements identify `platform=WendyOS`.
Permit UDP 5353 for mDNS plus the enabled carrier ports. `tls_listen` optionally
enables an independent native TLS peer listener alongside the explicit manual
TCP baseline. Signed app TLS endpoints are advertised only with their own app
listener in the separate native VIP integration layer.

Either full identity may initiate. Outbound mTLS pins the discovered complete
tenant/device principal. Inbound mTLS accepts an unknown enrolled same-tenant
device, derives its identity only from the verified certificate chain and then
checks selection, duplicate convergence and the identity-bound link hello.
Discovery, source IP and hello do not authenticate a peer. Every handshake,
including resumption, rechecks current trust and identity expiry. The unknown
LAN listener has a separate bounded server ticket domain. QUIC Retry verifies
source reachability; the shared 64-connection LAN policy bounds incoming
handshakes and live connections before TLS across all interfaces. Stalled handshakes retain a slot only until the
existing QUIC handshake timeout; native TCP TLS setup uses an eight-second
budget. No 0-RTT application data is accepted.

Each interface owns a single UDP socket/QUIC transport shared by all its peers.
Disconnecting or rejecting one peer closes only that QUIC connection. Interface
removal, cancellation or listener/mDNS failure closes the worker's endpoint,
pending handshakes and attached links before restart. Existing link costs,
control stream, carrier DATAGRAM framing, Babel/TUN and MTU remain unchanged.

Connection scheduling shares `ConnectionPolicy` and `CandidateQueue` across all
providers, with these default limits:

| Transport | Outgoing connections | Concurrent outgoing setup | Total incoming + outgoing |
| --- | ---: | ---: | ---: |
| BLE | 2 | 1 | 3 |
| Wi-Fi Aware | 2 | 2 | 4 |
| Ethernet, infrastructure Wi-Fi or configured TCP (each) | 2 | 2 | 64 |

Interfaces of the same carrier share a budget. Ethernet and infrastructure
Wi-Fi use independent policies. The CLI can change outgoing and total limits
independently for each carrier.
Pending setup reserves outgoing and total capacity, preventing concurrent
attempts from overshooting the established-connection limits. Incoming attempts
can use remaining total capacity after the outgoing target is reached. The node
also retains its existing 64-link global resource bound.

Candidate selection shuffles unpenalised candidates. Failed connections move
behind them for 30 seconds; penalised candidates are ordered oldest failure
first, so another failure moves a peer to the bottom again. Capacity or pacing
skips do not penalise a candidate. BLE retains its existing five-second outbound
start pacing, independently of its one-setup-at-a-time limit.

A progressing incoming attempt suppresses new outgoing setup to that peer once
its address or identity can be associated with a candidate. Stream transports
observe successful handshake reads/writes; NAN reports negotiation milestones.
Suppression expires after five idle seconds and ends on teardown. This is a
bounded hint, independent of certificate verification and existing handshake
deadlines. There is no UUID eligibility filter or isolated-node grace timer.

Crossed connections may still race. After certificate verification and mesh hello,
both ends retain the same preferred connection:
lower UUID initiates for LAN/configured TCP/NAN, higher UUID for BLE. A sole
reverse connection remains usable; no existing connection is retired just
because a preferred attempt started. Arbitration completes before peer TUN
creation, route publication or catalog visibility. Only the losing stream/QUIC
connection is closed. BLE never disconnects the whole BlueZ device/ACL during
this decision.
NAN tracks NDP incarnations independently and reference-counts shared underlay
neighbours, so one path cannot remove another path's neighbour entry. Ambiguous
firmware events do not select an arbitrary path for teardown.

A cheaper LAN link still replaces a slower link only to the same principal;
LAN does not consume radio capacity. The shared carrier preference can retain
NAN when shedding duplicate BLE links, independently of connection limits.
`HasCheaperLink` requires `PeerLink.ForwardingReady`: a Babel-reachable neighbour
with its authorized /128 selected and installed through that carrier.
Only a fresh candidate for BLE can displace a redundant BLE link; NAN-only
presence cannot use the freed Bluetooth slot. Failed or expired candidates and
devices already reached on another carrier do not displace the fallback.

Before changing kernel networking state, the router checks actual IPv6 policy
routing and TUN APIs. Setup failures identify the failed operation and relevant
kernel requirements. Linux images need IPv6 policy tables, dummy interfaces and
TUN support; container UDP interception additionally needs TPROXY support. An
agent update cannot supply kernel features compiled out of an installed image.

## Operator identity and Bluetooth admission

Operator credentials preserve the complete operator principal and bind a
separate persistent installation UUID. They authorize an operator router, not
an enrolled device identity. Certificate exchange retains distinct pending
operator chains by principal and leaf hash, so concurrent certificates for the
same operator do not overwrite each other's pending material. These fetch hints
still require independent certificate and signed-origin verification.

The Linux Bluetooth provider offers `meshoperatorlink.RouterALPN` only when the
node supports `AttachOperatorStream` and its credentials have primary operator
trust anchors. It verifies operator sessions with `VerifyPrimaryOperator` and
admits at most one through a separate bounded pool. That pool shares the radio
and TLS admission gate but does not consume device-neighbor leases. Operator
TLS session tickets are disabled; device session-ticket admission is separate.

## Linux operator policy and warm rollback

Device destinations still use IPv6 table 18865 with rule priority 18865; peer
ingress retains rule priority 18866. Operator destinations
(`fd45:b891:5680::/48`) use their own table and priority 18870, with rule
protocol 186. UDP VIP and Internet sharing slots 18867–18869 are separate.
Both mesh tables have permanent unreachable defaults; operator routes,
including applicable learned defaults, are installed in both tables so host
traffic and peer transit use the same paths.

The separate operator table and priority let pre-operator agents restart and
complete reset cleanup after a WN5 crash or binary replacement without a
reboot. Those agents leave the operator rule and unreachable fallback
untouched; a later WN5 startup/reset reclaims them. Earlier WN5/rehearsal
builds also placed the operator rule in table 18865 at priority 18865, reusing
the existing device-policy slot. WN5 migrates that exact legacy signature
before installing current policy. A device already rolled back to an older
agent with the legacy rule still needs a reboot, removal of that exact stale
rule while mesh workers are stopped, or one run of the updated WN5 agent.

Startup and reset inspect both tables before deleting kernel objects. Unfamiliar
rules or routes remain conflicts, with the offending rule's family, priority,
table and selectors reported. Cleanup failure continues to gate enrollment.

`TestKernelOperatorPolicyIsolatedNamespace` checks migration, real operator route
lookups, fallback repair and withdrawal. `TestKernelOperatorWarmRollbackIsolatedNamespace`
also runs a test binary from an unmodified pre-operator checkout after killing
WN5 with SIGKILL. Build both localmesh test binaries for the test host's Linux
architecture, then run the WN5 binary in a disposable privileged Linux container
with `iproute2`, `iptables` and `/dev/net/tun` available:

```sh
WENDY_LOCALMESH_ISOLATED_TEST=1 \
WENDY_LOCALMESH_ROLLBACK_BINARY=/tests/pre-operator-main.test \
/tests/wn5.test -test.v -test.run '^TestKernelOperator.*IsolatedNamespace$'
```

The rollback regression uses fixed pre-operator main commit
`581bff3a8aeb368680f346a9785934eef14848d7`. It exercises that version's kernel
restart and unenrolled reset cleanup, then verifies that WN5 can clean the
remaining policy.

The required **Mesh operator policy and rollback** CI job builds that revision
and `ceef5cfa15f6739b04559a365a617e1dd287ae47`, main immediately before WN5,
without changing either checkout. It runs both rollback versions through
`.github/scripts/test-operator-policy.sh` in separate mount, network and PID
namespaces on a disposable Linux VM. The job also requires operator policy
migration/withdrawal and DNS cleanup to pass, and rejects skipped cases.

These tests qualify kernel-state cleanup only. Full mesh-service rollback to a
pre-operator agent remains unqualified; read the
[version compatibility limits](../../cli/assets/docs/development/local-mesh-radio.md#version-compatibility)
before downgrading.

## LAN and Wi-Fi Aware discovery

Both carriers advertise the same enrolled device principal and tenant-scoped
default mesh hint. The hint is the first eight bytes of SHA-256 over the exact
UTF-8 string `tenant:<canonical-tenant-uuid>:default`, without a newline. It is
an untrusted connection filter; QUIC mTLS still pins the complete principal.
Separate named-mesh certificate authorization is not implemented.

LAN discovery uses `_wendy-net._udp.local.` with TXT fields `protocol=quic-v1`,
`principal=<SPIFFE URI>`, `mesh=<16 lowercase hex characters>` and `version=1`.
SRV port, host and address records retain the native UDP contract. Versionless
advertisements still require the native UDP service and `protocol=quic-v1`;
the former TCP service is incompatible. Readers reject unsupported or malformed
explicit versions and duplicate keys, comparing keys without regard to case as
required by DNS-SD; unknown additional TXT keys are allowed. The additive
version field is compatible with native UDP readers that ignore it.

Synchronized Wi-Fi Aware discovery keeps service name `wendy.mesh.v1`. Its SSI
is binary, with all offsets below measured in bytes:

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 4 | ASCII magic `WNAN` |
| 4 | 1 | Binary payload version `0x01` |
| 5 | 1 | Flags: bit 0 means mesh hint present; bit 1 means TLS-only peer; other bits are advisory |
| 6 | 16 | Tenant UUID, standard network-order UUID bytes |
| 22 | 16 | Device UUID, standard network-order UUID bytes |
| 38 | 8, optional | Raw mesh hint bytes, without hex encoding |

The required prefix is 38 bytes without a mesh or 46 bytes with one. Version 1
readers accept up to 255 bytes in total and ignore optional appended fields and
unknown advisory flag bits. Both UUIDs reconstruct `spiffe://wendy.sh/tenant/<tenant-uuid>/device/<device-uuid>`; the
URI template is fixed by this protocol version. Explicit nil UUIDs preserve
the existing identity contract. An all-zero hint is present if its flag is set;
it is not an absent mesh. Current enabled providers advertise the default mesh.
Mesh-less presence is representable but cannot initiate or accept a mesh path.

Publication, subscription, NDP requests, NDP responses and counter confirmations
all carry the same SSI. The supplicant control socket uses a hex rendering of
these bytes; that representation is decoded before transmission on the radio.
Discovery, incoming NDP requests and counter proposals must pass tenant and mesh
checks before affecting peer selection or creating/accepting a path. TLS-only
peers are parseable, but this QUIC provider excludes them before peer selection
or NDP admission because they have no common transport. Unsupported versions,
payloads shorter than the required prefix and payloads longer than 255 bytes
are rejected.

This binary v1 replaces the previous textual `wendy-nan:1:<device-uuid>`
advertisement. There is deliberately no legacy fallback: the old advertisement
lacks the tenant and mesh needed for early filtering. Update NAN peers together;
other carriers retain their existing wire compatibility. Discovery protocol
versions are independent of the authenticated mesh ALPN/hello version.

The full principal is now exposed to nearby NAN observers, as it already is on
the LAN through mDNS. This filter avoids ordinary cross-tenant connection loops;
it cannot prevent a sender from advertising a forged local-tenant claim. Only
certificate verification authorizes the link.

## Wi-Fi Aware recovery

Repeated failed data paths can trigger one retry of the router's private NAN
interface during an outage. A neighbor must remain authenticated for a full
minute before this private-interface retry becomes available for a later
outage. Discovery messages and transient handshakes cannot renew that budget.

The stronger radio-wide recovery still requires ownership of the shared NAN
interface, no application-owned NAN interface and the existing no-receive
evidence. It remains limited to one attempt per provider run. Recovery never
restarts the supplicant or station Wi-Fi.

## Ordinary stream peers

Ordinary peers share signed v4 manifests, certificate descriptors and chunk
requests, HAVE/WANT/GONE dissemination, and Babel exchange. TLS stream carriers
negotiate `wendy-local-mesh-ble/2`; router QUIC negotiates `wendy-net-router/3`.
Control frames contain a four-byte big-endian length followed by CBOR, bounded
to 64 KiB. The stream multiplexes control and Babel/IP datagrams through the
existing bounded writer. Tunnel MTU remains 1320.

The original leaf protocol, leaf listener, radio peer configuration and delegated
`wendy-net-endpoint/2` strategy are retired. No endpoint route offer/ready exchange
or delegated route origin is accepted. Each ordinary peer supplies its own
signed Babel origin; the node passes Babel's selected routes to the kernel.
Lite carrier discovery and listeners use the host radio and TCP runtime.

The stream writer gives directory/Babel the first turn, then alternates with
waiting IP packets. A proof backlog cannot monopolize the writer, and fragments
of an admitted IP packet are written together.

## Identity and addressing

The complete principal
`spiffe://wendy.sh/tenant/<tenant-uuid>/device/<device-uuid>` identifies a device.
Credentials, certificate caches, directory records and configured peers use
that identity. Cloud's `asset_id` carries the same certificate device UUID.
Authenticate its full principal and tenant before using it as a network
identity; a database field alone grants no authority.

Mesh certificate validation uses the later of wall time and a progressing local
boot anchor from the provisioned leaf, validated config clock floor or systemd
saved-clock stamp. While boot time is uncertain, only leaf NotBefore receives up
to 24 hours of grace beyond that base; direct signed-time recovery clears it.
The anchors require trusted local administrators and do not prove current UTC.
Peer announcements cannot change them. Issuer trust, signatures and path expiry
still apply. This policy does not change OS time or LAN/Cloud validation defaults.

Mesh-native agent ingress uses an in-process handoff with independent inner mTLS
and the ordinary server's tenant and RPC-role checks. During boot uncertainty,
authenticated operators retain management access; device credentials still
cannot invoke HostShell or either tunnel RPC.

Each wendy net verifier may reuse successful certificate-path signature verification
for up to one minute of monotonic time, within 256 entries and 8 MiB of certificate
bytes. The key includes every presented DER entry, including unused issuers.
Current leaf validity, the verified path's expiry, full principal and tenant, and
the configured identity authorization callback still run on every lookup. The
independent certificate lifetime policy still limits leaf validity windows.
Live verifiers also consult issuer-signed CRLs. Agent and CLI refresh registered
URLs every five minutes or halfway to `NextUpdate`, whichever comes first.
Accepted CRL changes invalidate cached paths immediately. Every second, the node
checks each carrier's original certificate chain. A carrier whose certificate a
verified CRL lists closes and loses its Babel link and forwarding interface. A
renewed leaf for the same principal does not rescue an old carrier. Directory
and route-authority lookups also reject revoked identities.

Only positive revocation closes a carrier. A missing, unreachable or expired CRL
never does, so an outage or an offline site keeps its mesh, and the node does
not judge its own identity. Verified CRLs persist across restarts. See
[CRL verification](../../shared/revocation/README.md) for the evidence levels,
fetch limits and scope. Rollback of the verifier's actual clock
forces a fresh path check. Concurrent callers' snapshot timestamps retain their
own validity bounds without evicting newer proofs or extending cache lifetimes.
Failed checks are not cached, and new credentials or trust create a fresh cache.

The ULA address contains `fd45:b891:567f::/48` followed by the last ten bytes of
the device UUID. Each peer TUN carries the complementary `fe80::1` / `fe80::2`
pair derived from full UUID ordering. The Babel router ID comes from a permanent
interface MAC when available, otherwise a tagged random value. Safety state
persists it with the device principal and Babel feasibility history across
restart; it is not a certificate identity.

## Route admission

Every finite remote route requires a live version-4 authorization signed by the
destination device. The manifest binds its full certificate principal to its exact
Wendy Net /128, Babel origin router ID, and origin sequence number. An authenticated
neighbour can relay that proof unchanged, but cannot sign for another device,
advertise an aggregate, or advance another origin's sequence number. Version-1
through version-3 manifests are unsupported, including directory-only presence.

The signature preimage is the bytes `wendy-local-mesh/manifest/4` followed by a
NUL byte, the canonical full principal's UTF-8 byte length as a four-byte
big-endian unsigned integer, those principal bytes, and the exact CBOR body
bytes. Ed25519 signs this preimage directly; P-256 and RSA sign its SHA-256 hash.
Binding the complete principal prevents a proof being relabeled into another
tenant even when both tenants trust the same key and device UUID. The CBOR body
is not reserialized for verification.

Nodes publish a lease of at most 15 minutes every five minutes, capped at the
verified certificate path's expiry. Certificate trust is checked first. Signed
`Issued` and `Expires` must fit the signing leaf's validity window, `Expires`
cannot outlive the selected path, and their positive difference is the lease
duration. The version-4 signed bytes are unchanged; receiver UTC is not a
manifest freshness gate. The origin's persistent revision orders announcements.
A Babel sequence change is persisted and signed before its updates are sent.
Proofs travel over the existing reliable control stream; Babel datagrams remain
unchanged. A datagram that arrives before its proof is dropped. On a newly
verified tuple, the receiver requests the current prefix advertisement using
Babel's existing Route Request; periodic updates remain a fallback.

For a pure sequence advance, the receiver can retain the preceding verified
authorization until the matching finite Babel candidate is usable. It retains
no old payload and neither exports nor persists that authority. The original
receiver deadline, original certificate-path cap and current entry's certificate
deadline bound it. Changes to other advertised fields, withdrawal or invalidation
of either proof clear it immediately. Once the replacement candidate is usable,
`CompleteRouteHandoff` atomically retires the old authorization without an
intermediate unreachable route. The proof alone does not establish a route.

Receivers expire payloads by the signed duration using monotonic time and retain
revision/hash watermarks, including withdrawals, in RAM for ten durations from
first admission. Only a higher verified revision renews these periods. The
one-second maintenance tick removes expired records, queued gossip and route and
service projections. Withdrawal or loss of certificate trust removes eligibility.
Conflicting address claims fail closed; router IDs grant no address authority.

After watermark expiry or restart, a delayed record can receive one local lease.
These proofs do not establish origin age, honest metrics, reachability,
forwarding or payload source authenticity. Babel feasibility, split horizon,
loop prevention and end-to-end authentication still apply. Hop-local retractions
remove only that neighbour's candidate.

Router QUIC links require hello version 2, ALPN `wendy-net-router/3` and the
authenticated IP carrier capability described below. BLE TLS uses hello version 1
and `wendy-local-mesh-ble/2` without router IP capabilities. Both router carriers
include the complete signed route/service manifest, certificate exchange and
HAVE/WANT dissemination. Services share their parent manifest revision and lease.
Every carrier requires the binary wire format and current signed manifest schema.
No automatic schema downgrade is attempted. Older version-4 peers keep their
UTC lease checks and may not bootstrap a stale node until its clock corrects;
this receiver-local policy adds no new signed format or control message.
Public gRPC messages and application-session ALPNs are unchanged.

Manifest projection, route authorization and synchronization require the exact
currently admitted wire signature to verify under the principal's current cached
certificate. A same-principal key renewal cannot lend trust to a signature made
with the old key. Same-key renewal can retain a valid signature, subject to the
current chain lifetime and the original signed lease. Re-signing an identical
body with a new key can replace an invalid old signature without renewing its
lease or replay receipt. Queued exports use that exact wire and its matching
current certificate chain together. Unchanged leaves reuse only the signature verdict;
current chain trust and expiry are still checked on every read.
A warm receiver may still hold a previous key while fetching an explicitly
advertised replacement chain. Only that active same-neighbour exchange can
defer a signature failure for a different leaf, or a manifest lifetime beyond
a different exact cached chain (including renewed issuers behind the same
leaf). The bounded pending wire keeps the exact descriptor and its first
deadline, retaining only the original bounded local monotonic fetch allowance;
raw signed absolute expiry does not extend pending-resource retention.
Replacement or timeout discards it,
and successful chain completion still requires normal signature, lease and
replay verification. Invalid signatures and overlong certificate lifetimes
outside that transition, or after replacement verification, remain fatal.
The one other exception is a signature mismatch, or an issue date before the
current leaf's validity, at a revision below the origin's admitted replay floor,
as a neighbour relays after a fresh-key renewal. It would be refused as stale
even if it passed both checks, so it is dropped without closing the carrier; it
stays unverified, changes no state and gets no receipt. At the current or a
newer revision both failures remain fatal.

## Control and payload flow

Router QUIC uses ALPN `wendy-net-router/3` and hello version 2. Its authenticated
hello keeps the tunnel MTU at 1320 and baseline datagram limit at 1100, and
independently advertises an IP carrier receive limit of 1100 or 1329. A complete
tunnel packet can use one nine-byte-header carrier datagram when the peer and
current validated QUIC path support it. Otherwise the original 1091-byte fixed
fragment positions apply. QUIC starts at a 1200-byte UDP payload and may probe
up to a 1400-byte ceiling; application QUIC and tunnel/container MTUs are
unchanged. TLS stream carriers retain their own ALPN and framing, and do not advertise
the router QUIC datagram capability.

Nonblocking datagram admission drops on queue pressure without withdrawing a
healthy routing link. A synchronous whole-frame size refusal may fall back
before any piece was admitted; a partially admitted fixed-form packet never
restarts. Missing pieces remain ordinary IP loss. Accepted enqueue is not a
wire or delivery receipt.

For bounded operator diagnostics, setting `WENDY_NET_CARRIER_DIAGNOSTICS=1` in
the agent environment before startup emits a `wendy net carrier stats=` JSON
journal row at most once per active router-QUIC link every five seconds. The
version-1 row identifies the authenticated self/peer and link ID and includes
`tx` configured packet/IP body, negotiated peer IP body and current QUIC body
capacity plus enqueue/drop counters, and
`rx` reassembly counters and bounds. `CurrentDatagramKnown` distinguishes an
unavailable capacity query from a measured value. `Fragments`/`Bytes` in `tx`
count accepted IP datagram bodies including their carrier header, not wire
bytes; `WholePackets` includes already-small packets. `FragmentedPackets`
counts attempts whose first fixed fragment was accepted, including partial
loss. `QueueDrops`/`SizeDrops` include IP and Babel refusals; `WholeFallbacks`
counts size-refused whole attempts that try the fixed form. Counters reset on
link replacement. Diagnostics are off by default and add no wire traffic.

BLE first contact always performs a full TLS handshake because discovery has
only a UUID hint. Once the certificate, tenant, self-identity, hint and ALPN
checks succeed, its post-handshake ticket is collected into the verified full
principal's existing bounded session cache. The first reconnect to that known
peer can therefore resume. An unidentified radio never receives a cached ticket.
Resumed links still recheck identity authorization; ticket expiry, eviction or
credential replacement falls back to a full handshake. The previous connection
must have processed its session ticket before disconnecting.

Each authenticated QUIC neighbour link has one bounded reliable control stream
and independent Babel/IP datagrams. TLS byte-stream adapters multiplex those
frame types through one bounded priority writer, with separate bounded IP
queues and packet-age limits for slow carriers. QUIC permits a certificate
flight of at most 64 KiB per encryption level to carry the enrolled Cloud v2
chain; chain verification and principal pinning remain mandatory. WendyOS explicitly configures that bound through the pinned
[Wendy QUIC fork](https://github.com/wendylabsinc/quic-go/blob/wendy-v0.62.0/WENDY.md);
the upstream default remains16 KiB.

Signed device manifests advertise name, agent port, revision and an absolute
expiry. Version 4 also binds the signed route origin and permits bounded optional
metadata extensions. Its service array is the complete current app-service
set. Removing an entry withdraws it; there is no independent service signature,
inventory, freshness exchange or service gossip runtime.
Every receiver verifies the origin's certificate and signature before relaying
an accepted version to its other neighbours. Missing certificates cause a
bounded pending record and an identity request to the sending neighbour.
Identity announcements carry an ordered list of SHA-256 certificate hashes.
The receiver reuses individual certificates from its own enrolled chain,
authenticated handshakes and previously verified identities. It requests only
the first missing chain element, in sequential chunks of at most 1,024 bytes.
The directory and neighbour links share the same
bounded byte pool; only the first announcing supplier is asked. Disconnect
releases its request immediately, and a silent supplier yields to another
announcing neighbour after 30 seconds without progress. Routing and application
frames can be transmitted between certificate chunks.
Requested directory replies use a separate reserve of32 frames/64 KiB while
the control writer is full. They drain before new gossip; admitted frames keep
their original order. Protocol overload still closes the bounded peer link.

The assembled chain is independently verified under current trust, principal,
tenant, expiry and renewal rules before admitting its manifest. Hashes identify
bytes only; fetched intermediates never become trust anchors. Known bytes do
not bypass verification after trust changes.

The additional RAM pool retains at most 8 MiB, including reserved unfinished
downloads, 4,096 completed elements and 128 pending element fetches. An element
is limited to 64 KiB. Unverified completed elements expire after two minutes;
verified elements last at most 24 hours, capped by chain expiry. Existing disk
identity caches still persist verified full chains with their own 1,024-entry,
8 MiB and 24-hour bounds. Restart can reuse those chains; unverified fragments
are never persisted.

Certificate exchange uses raw DER on the existing reliable control stream.
TLS uses the same provisioned identities and trust anchors. Unknown
optional control kinds and gossip operations are consumed within their frame;
unknown optional manifest fields remain in the exact signed body. Unsupported
manifest versions and required extensions do not advance replay state.
Timestamp control relays bounded nonce-bearing requests to the fixed public TSA
inside authenticated peer streams. Replies are pulled in 1 KiB pieces; pending
replies share the existing maintenance tick and control queue. LAN also exposes
the fixed signed-time relay on port 43025 for bootstrap, and BLE advertises a
separate ciphertext-only HTTPS relay on PSM 130.

Each authenticated router carrier advertises the current inventory once on
attach, starting with the local proof. Later directory changes schedule HAVE
messages only for the changed origins. Each carrier retains pending origin
keys while replies or a full control queue block them, then advertises the
latest live digest for each pending origin as the writer frees queue capacity.
Coalesced actor notifications resume this work while preserving reply priority;
the maintenance tick remains a fallback when the actor event queue is full.
A temporary signing identity miss leaves that origin pending while other
origins can still be advertised.

Router QUIC and TLS stream hellos advertise optional `hb: true` when their
Node accepts compact manifest inventories. Operator-router hello/ready frames
negotiate the same capability; raw operator-link consumers must explicitly opt
in with `meshoperatorlink.WithManifestHaveBatches`. Both authenticated endpoints
must advertise support. Missing/false capabilities retain ordinary singleton
HAVEs, because older readers consume unknown operations without replying.

After the initial singleton local proof, negotiated carriers pack queued HAVEs
into `manifest-haves` controls: `a` holds concatenated 32-byte manifest
SHA-256 digests. Writers group at most two entries to keep individual
inventory frames short on slow carriers; receivers accept up to eight. A singleton
retains the ordinary gossip representation.
Repeated digests, incorrect lengths, more than eight entries and unrelated fields
are rejected before consuming hints. Each digest follows the same HAVE/WANT
path and signed-manifest admission rules. This is transport compression only:
all live origins are advertised on every carrier attach, with no assumption
that another carrier, a previous session or the receiver still holds them.

The sender retains independent origin, cancellation and deadline ownership for
each packed entry and rechecks them, including current signing identity trust,
at queue admission, maintenance pruning and transport write. Invalid entries
are removed individually; temporary identity failures keep their normal retry.
The receiver reserves the worst-case one reply per digest before consuming any
entry. The eight credits kept free from bulk producers cover the maximum accepted
batch, so paired receivers can progress without waiting for extra credit from
each other. Its carrier-independent 32-frame/64 KiB reply reserve also covers
that bound, even with a constrained writer channel. A pressured frame waits
as the single pending ingress and resumes unchanged once sufficient credit is
available; it never retries a partly consumed prefix. This can delay the first
WANT behind older replies, while reducing total inventory bytes and frames. At 8 kB/s a two-entry
control serializes in 11.25 ms, compared with 8.25 ms for a singleton HAVE.
This increases the maximum per-frame serialization delay by 3 ms.
The smaller writer limit preserves interleaving opportunities compared with
filling every frame to the protocol maximum.
Full signed records are sent only on request between routers. Duplicate
revisions do not renew their expiry.

The node uses one 15-minute manifest lease for route, presence and services.
An edit publishes immediately when idle. Edits within one second coalesce into
the latest complete state. After five quiet minutes the node renews its own
signed manifest, which schedules a HAVE for that origin. Babel sends datagram
Hellos every second and Updates every 16 seconds. Reliable stream links can
use a longer per-link Hello interval. Origin revisions remain durable.
Receiver payloads and ten-duration watermarks are RAM state, so after a restart
a receiver can learn a delayed record for one local lease.

The payload path is IPv6 through peer TUNs and the selected Babel next hop. A
1320-byte logical packet uses the negotiated whole form when current capacity
permits, or bounded fixed-position fragments reassembled at the neighbour.
Raw IPv4 is rejected. A scoped policy table and
unreachable guard prevent missing routes from falling through to the ordinary
uplink. Interfaces disable automatic address generation and router
advertisements. Startup checks all reserved links, rules and routes for
ownership before reclaiming a crashed instance's state; foreign state is
refused intact. IPv6 forwarding has a shared crash journal and scoped firewall
grant so enabling transit preserves the host's router-advertisement behaviour.

Receive reassembly reserves at most 32 incomplete packets and 42,240 bytes per
link. Missing halves expire ten seconds after the first accepted piece;
duplicates do not extend that allowance. A full receiver evicts the oldest
incomplete packet so fresh traffic can progress. A fixed 1,024-ID serial window
suppresses retired IDs and stale unknown pieces across sequence wrap, while a
retained pending packet may still complete after newer traffic advances the
window. The receive owner expires idle buffers without closing a healthy
carrier. Per-link `Reassembly` snapshots report received IP fragments/bytes,
completion, duplicate/stale/invalid pieces, expiry/eviction/discard counts and
current/peak reservations. These are hop-local receive counters, not app-message
metrics or proof of delivery.

Application services derive from the same verified manifest directory.
Internet-sharing overlays and physical LAN service projection retain their own
policy and runtime layers.

## Application names and direct app paths

The app DNS resolver accepts `device-<uuid>.wendy.internal` and one-label
`<device-name>.wendy.internal` within the enrolled tenant. UUID names pin a local
VIP; exact friendly labels merge currently admitted signed device manifests
and authenticated Cloud roster entries. Conflicting principals fail closed.
Valid enrolled names retain repeated hyphens. Compatibility org-qualified
aliases keep their legacy normalization. Updated WendyOS devices publish the
registered name from their authenticated Cloud roster in the existing manifest
name field. Republished names use the durable revision gate. An empty name
withdraws the alias while preserving the route.
Custom DNS resolvers answer short friendly names with
[`mesh.ExactResolver`](../mesh/dns.go)'s
`ResolveExact(name string) (meshid.Device, bool)` method.
The UUID form uses the enrolled identity and
VIP table. All supported UUID hostname spellings for a device share one VIP
allocation.

## Cloud app relay

The VIP dialer prefers the local mesh. A missing local route permits Cloud
fallback. A local port or identity refusal is terminal.

The device-originated Cloud relay uses the symbolic `wendy-app` service. Cloud
checks the current same-tenant enrollment, binds the request signature to the
device certificate, and checks live destination-scoped `tunnel:request`
access. The destination validates the signed instruction against the service
catalog and dispatches it to its in-memory application TLS listener.
The listener verifies the peer and looks up a live published app port.
The existing operator relay has separate authorization and dispatch.
See the [Cloud admission design](https://github.com/wendylabsinc/cloud/blob/de2ef3c6999db2bab6a0f3be0417e5835fc58ee0/docs/tunnel-port-forwarding.md#device-application-sessions)
and the [receiver-first rollout contract](https://github.com/wendylabsinc/service-protos/blob/95aac79ceeaf3bf62ee586f711e225af4c39cd75/docs/contract-ledger.md)
for version and deployment requirements.

## Cloud relay presence

Cloud relay presence checks its TCP source address every ten seconds. If that
address disappears when a borrowed interface is withdrawn, presence ends,
invalidates its old lease and reconnects through the current route. When the
source remains assigned, a changed preferred source must persist for two checks
and pass a broker TLS transport probe before reconnecting. Failed probes back
off to five minutes; they do not delay offers or lease expiry.

Gateway DNS listens on the device ULA and accepts mesh ingress. `HostPolicy`
now only manages resolver selection and restores its owned resolver changes.
The kernel feature contract is checked by WendyOS-Builder's
`recipes-kernel/linux/mesh-internet.inc`.

## Shared HAVE/WANT announcements

`netgossip.Pool` is shared by router neighbours through
`ControlHub.Announcements()`. Its active announcement class is the complete
signed device manifest, including route authorization, presence, services and
withdrawal revisions.

The artifact ID is SHA-256 over the domain `wendy-mesh-artifact/1`, its one-byte
type, a big-endian four-byte envelope length and the deterministic signed CBOR
envelope. The domain ends with NUL. The signature is included and forwarded
unchanged. Digest fields carry 32 raw bytes in CBOR byte strings.
Each gossip message has version 1 and an explicit artifact type:

- `have`: availability hint containing a digest, with no signed body.
- `want`: digest plus a nonzero request ID scoped to the neighbour session.
- `data`: matching digest/request, total bytes, offset and at most 1,024 bytes.
- `unavailable`: matching request whose body is no longer available.
- `gone`: proactive removal of this neighbour as a supplier for the digest.
  A waiting requester can immediately choose another announcing neighbour.

If B and C advertise the same object to D, D selects only one supplier. The
other remains an alternate. Complete bytes awaiting origin verification retain
the claim, so certificate repair cannot start another full download. Only a
verified, admitted object is advertised onward. Unsolicited full records are
rejected on router links. Digests, availability hints and download completion
never advance signed revision/generation receipts or grant route authority.
When the per-carrier limit for manifests awaiting identity verification is
reached, excess bodies are dropped. A later publication from that origin
gives the receiver another chance to download and verify its manifest.

Disconnect immediately releases an owner's claim. Thirty idle seconds without
an accepted DATA chunk permits an alternate; polling and repeated HAVEs do not
extend the timeout. Request IDs ignore responses from a superseded download.
Normal delivery downloads each object once; timeout recovery can still receive
late bytes already queued by the previous supplier. Small bounded chunks expose
progress without waiting for a whole large announcement or adding a round trip
for every chunk. A poll emits at most eight chunks and four new requests.

The shared pool bounds known receipts to 4,096, pending objects to 128, suppliers
per object to 64, active downloads/uploads to 16 each, and active transfers per
session to four. Envelopes are at most 40 KiB and cached payloads at most 8 MiB.
Evicting payload bytes retains the pool's bounded verified receipt only until
its receiver-local deadline. The separate compact origin watermark suppresses
same or lower revisions for ten signed durations without retaining full bodies.
A serving router can recover evicted bytes only through a keyed lookup of the
currently admitted authoritative record. Expired records and queued transfers
are removed during idle maintenance. Unknown requests never scan the directory.
Authenticated stale bodies receive short suppression receipts; expired or
unverified certificate-wait bodies release their claim without a shared receipt. Advertised
hints expire after two minutes. No cache is seeded from durable generation
receipts when the actual body is absent after restart.

Offers, delayed WANTs and authoritative manifest loaders require the exact
currently admitted signed record and its current trusted chain. Requested DATA
is preceded by that exact chain's descriptor, at most once per chain during the
certificate fetch lease; a changed chain refreshes the hint immediately. HAVE
still occupies one queue slot. Already queued summaries may receive UNAVAILABLE
after renewal, and already queued DATA must pass ordinary current identity,
signature and signed-lease validation at the receiver before it grants authority.

A known manifest digest with cached verified bytes may repair a missing trusted
identity without another body download. This uses the existing bounded pending
identity exchange and preserves its original lease and replay floor. A currently
trusted replacement key never lends authority to an obsolete signature. If the
body was evicted and its authoritative loader cannot validate current trust,
repair waits for a later publication or lease cycle; no directory scan or extra
artifact metadata is retained for this case.

First delivery adds a request round trip per relay hop; larger bodies also drain
through the bounded chunk scheduler. Complete-manifest replies use the existing high-priority directory queue and
bounded reply reserve while retaining application packet fairness. The existing immediate route
reevaluation runs after proof verification; early Babel updates can be rejected
until their requested proof arrives and periodic Babel updates repair ordering.

## Verification

From the WendyOS root:

```sh
go test -race ./go/internal/agent/localmesh ./go/internal/agent/hostnetwork
go vet ./go/internal/agent/localmesh ./go/internal/agent/hostnetwork
```

Linux tests with `WENDY_LOCALMESH_ISOLATED_TEST=1` change interfaces, routes and
forwarding. Run them only inside a disposable privileged container/network
namespace, never in a host or Jetson management namespace. The container needs
`iproute2`, `iptables`, `iputils-ping`, `/dev/net/tun` and IPv6 enabled. Namespace
tests do not establish physical radio performance.

## Combined service projection

`meshcatalog` stores authorized local app-service intent and submits the complete
replacement list through `ControlHub.ReplaceServices`. Remote records derive
from verified, live device manifests. Catalog projection requires a selected
reachable Babel route for remote devices; it has no second synchronization gate,
identity cache, signature owner, inventory or network transport.

The WendyOS manifest advertises the application listeners that actually started:
QUIC and, when available, TCP with TLS. Lite can use the TLS endpoint without
QUIC. These signed destination endpoints are independent of the carrier used
by any particular hop; clients still authenticate the destination end to end.

## Shared application QUIC sessions

The application client retains at most one live outgoing QUIC connection per
destination principal. Concurrent TCP and UDP dials share its pinned TLS
handshake. A healthy connection with active flows remains reusable beyond the
ten-minute idle-session age limit. A temporary route outage cancels UDP flows
but retains the connection and its TCP streams; new flows require a fresh signed
route check and reuse that connection after recovery. Missing, withdrawn or
expired destination manifests, endpoint changes, credential expiry, and stale
session failures close the old connection before any replacement handshake.
This also ends its active TCP streams. A warm port request has a twenty-second
ACK bound for detecting stale sessions after a remote restart. Waiting for
stream credit or receiving a per-stream refusal does not retire the shared
connection; the attempted flow returns its bounded setup error while existing
flows continue. There is no
old-session draining overlap. This pool is separate from hop-by-hop carrier
connections and the native TLS application transport.

ALPN `wendy-app-mesh/2` permits reliable `WAS1` TCP streams and multiplexed UDP
flows in the same connection. Each UDP flow opens a reliable `WAU4` control
stream naming an authorized destination port and negotiating message/chunk
capacity; `WUA4` acknowledges admission. That control stream remains open for
the flow's lifetime. Each QUIC DATAGRAM starts with the control stream ID as an
8-byte big-endian integer, followed by the existing version-2 UDP message
fragment. Stream IDs are never reused within a connection. Unknown or closed
IDs are dropped, and closing or revoking one flow does not close other flows.

The maximum framed chunk remains 1,000 bytes: the flow prefix leaves 992 bytes
for the UDP message fragment, including its 20-byte fragment header. A lower
QUIC DATAGRAM capacity subtracts the 8-byte prefix before the message scheduler
reduces its chunk size. Complete application UDP messages still support 65,507
bytes and are delivered only after complete reassembly. DATAGRAM fragments
remain unreliable; they are not repaired through a reliable stream. Existing
per-flow, peer and node message/socket budgets and fragment scheduling continue
to apply. A session admits at most eight active TCP streams and 32 UDP flows,
subject to those resource budgets, so UDP controls do not consume TCP capacity.

Servers also accept ALPN `wendy-app-mesh/1` for older clients, retaining its
single-UDP-flow connection ownership and wire framing. Updated clients offer
both protocols during the authenticated handshake. TCP can use negotiated v1;
shared UDP requires v2 and returns an unsupported-protocol error for a v1 peer,
which must be upgraded. There is no second connection or downgrade retry after
an authentication failure. Native TLS UDP retains its separate framing.

## Application service discovery

Applications with the mesh network entitlement can browse signed Wendy Net
services over their private DNS-SD bridge. Remote services appear while the
origin has a live host route and a current verified device manifest containing
those services. Route loss withdraws their DNS records without renewing the
manifest lease; recovery projects only services still present and live.

When Ethernet or infrastructure Wi-Fi is enabled for Wendy Net, the same app
bridge also exposes services observed directly on those physical links. These
LAN advertisements are unsigned and remain local to this device. Each complete
DNS-SD service must name its on-link sender as its IPv4 endpoint. Projection
installs an app-specific /32 route and forwarding grant for the advertised TCP
or UDP port. Other ports and unsolicited LAN-to-app traffic remain blocked.
App-owned names and signed Wendy Net names take precedence over LAN names.
Goodbyes, lease expiry, interface loss and application shutdown revoke grants;
agent startup revokes inherited grants before reauthorizing current services.

LAN browsing excludes router discovery services (`_wendy-net._udp`,
`_wendy-net._tcp` and the former `_wendy-mesh._tcp`) from both app records and
follow-up type queries.
Ordinary app UDP services remain eligible, including those sharing a router host.
LAN browsing currently supports IPv4 endpoints and excludes Wendy Net carrier,
underlay and service address ranges. Namespace tests cover scoped forwarding,
withdrawal and coexistence with host Avahi; physical-link acceptance remains a
separate validation step.

## Desktop operator endpoints

The native macOS app uses the CLI session broker for mesh discovery and target
connections. Its bundled CLI runs the broker helper. Discovery uses the selected
organization's existing primary operator certificate and the broker's bounded
carrier discovery. It does not enroll the computer as a device.

Operator identities retain their complete SPIFFE principal and bind a separate,
persistent installation UUID. Multiple computers can use the same principal
without sharing their routing address or replay state. The signed version-4
manifest carries the operator owner and installation binding. Operator origins
cannot advertise a device agent or claim another device's route.

Desktop discovery preserves the broker's canonical `mesh://tenant/device`
selector and verified principal. Target RPCs use the broker's authenticated
connection policy. The desktop supplies its bundled CLI executable to the broker
because the SwiftUI executable cannot run CLI helper commands.

`PacketNetwork` separates routing from Linux interface management. Agents retain
their kernel backend, while the operator broker uses a private gVisor IPv6 stack.
The app's optional VPN extension provides host routing separately.

Device manifests may also include signed agent version, OS, device type, and CPU
architecture metadata. This optional metadata uses the version-4 binary encoding
and is copied when directory snapshots are returned.
