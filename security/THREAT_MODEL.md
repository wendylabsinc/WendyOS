# Wendy Agent — Threat Model

**Version:** 1.2  
**Date:** 2026-12-03  
**Scope:** `wendy-agent` daemon, `wendy` CLI and MCP server, embedded OCI registry, OTEL receivers, BLE stack, Wendy Net (mesh), device discovery, time sync

---

## 1. Overview

Wendy Agent is a containerised edge-computing platform that runs on IoT/embedded Linux devices (Raspberry Pi, NVIDIA Jetson, etc.). It exposes gRPC APIs for remote container management, WiFi configuration, Bluetooth connectivity, hardware access, and OS updates. It integrates with Wendy Cloud for certificate-based device provisioning and tunnelled remote access.

This document identifies assets, trust boundaries, threat actors, and STRIDE-categorised threats, together with existing mitigations and recommended controls.

---

## Changelog

### v1.2 — 2026-12-03
Network attack-surface review of the gRPC listeners, Bluetooth after setup, cloud
connectivity, discovery and Wendy Net. Corrected statements the code no longer matches:
the port table, the pre-enrollment port shutdown (TM-S-01), the device RPC allowlist and
image staging (TM-S-03), the agent update paths (TM-T-02), telemetry persistence
(TM-D-01), the BLE channels (TM-I-04) and the relay client (TM-D-03). Added
threats for discovery (TM-S-04), enrollment state (TM-S-05), Wendy Net (TM-S-06,
TM-S-07, TM-D-06, TM-E-04 to TM-E-06), handshake cost and holding (TM-D-04, TM-D-05),
the device clock (TM-D-07) and relay tunnels (TM-E-07).

### v1.1 — 2026-06-28
Reconciled against merged code. The following controls moved from "recommended" to
"existing mitigations": D-Bus hard-fail on missing proxy (TM-E-01), `/run/containerd/*`
mount deny (TM-E-02), `CAP_NET_ADMIN` separated from host networking (TM-E-03), baseline
seccomp profile (TM-I-05), default CPU/memory/PID limits (TM-D-02), hook command-injection
fix, debugpy loopback gating, CLI cert/org pinning, and pre-provisioning surface reduction
(TM-S-01 / TM-I-03). Open HIGH/CRITICAL items remain explicitly marked.

---

## 2. Architecture Overview

```
┌──────────────────────────────────────────────────────────┐
│  Wendy Device (Edge)                                     │
│                                                          │
│  ┌─────────────┐    gRPC mTLS     ┌──────────────────┐  │
│  │  wendy CLI  │◄────────────────►│  wendy-agent     │  │
│  │  (user)     │                  │  (root daemon)   │  │
│  └─────────────┘                  │                  │  │
│                                   │  ┌─────────────┐ │  │
│  ┌─────────────┐    BLE L2CAP     │  │ containerd  │ │  │
│  │  Mobile App │◄────────────────►│  │ (containers)│ │  │
│  │  (user)     │   mTLS (post)    │  └─────────────┘ │  │
│  └─────────────┘                  │                  │  │
│                                   │  ┌─────────────┐ │  │
│                                   │  │ OCI Registry│ │  │
│                                   │  │ :5000       │ │  │
│                                   └──────────────────┘  │
│                                          │               │
│                          ┌───────────────┼──────────────┐│
│                          │D-Bus          │gRPC TLS      ││
│                   ┌──────▼──────┐ ┌─────▼────────────┐ ││
│                   │NetworkMgr / │ │ Wendy Cloud       │ ││
│                   │BlueZ        │ │ (pki-core, tunnel)│ ││
│                   └─────────────┘ └──────────────────┘ ││
└──────────────────────────────────────────────────────────┘
```

### Network Ports

| Port | Protocol | Auth | Active When |
|------|----------|------|-------------|
| 50051 | gRPC plaintext | None | Unprovisioned devices; all services available on an open device (intentional design — provisioning is the mitigation; see TM-S-01). Also served when an enrolled device cannot load its key or certificate (TM-S-05) |
| 50052 | gRPC mTLS | Client cert, same tenant | Post-provisioned. On a Closed device: TLS with a trusted key |
| 4317 | OTEL gRPC | None | Always (loopback-bound) |
| 4318 | OTEL HTTP | None | Always (loopback-bound) |
| 5000 | OCI Registry HTTP/HTTPS | None / mTLS, same tenant | HTTP pre-prov, HTTPS post-prov |
| 5353/udp | mDNS | None | Always; announces the device, and Wendy Net when it is on |
| 5887/udp | Signed time relay | Roughtime signature | Network access enabled |
| 43023/udp, 43024/tcp | Wendy Net LAN carrier (QUIC, TLS 1.3) | mTLS, same tenant | Post-provisioned, per LAN interface |
| 43025/tcp | Timestamp relay | None | Post-provisioned, per LAN interface |
| 43021/udp, 43022/tcp | Wendy Net app sessions | mTLS, same tenant | After enrollment, on the mesh address. Network-enabled agents also listen on physical Ethernet and infrastructure Wi-Fi addresses for published app ports |
| 18867/tcp | Internet-sharing lease control | mTLS, same tenant | Sharing enabled; bound to the mesh address |
| 50058/tcp, 50059/udp | Wendy Net app proxies | None; serve only redirected app traffic | Always |
| BLE L2CAP | Setup channel (encrypted, unauthenticated) | None | Unprovisioned, open |
| BLE L2CAP | Management channel (TLS) | Operator cert | Post-provisioned |
| BLE L2CAP | Wendy Net carrier (TLS 1.3); timestamp relay | mTLS, same tenant; none for the relay | Post-provisioned, mesh BLE on |
| Wi-Fi Aware | Wendy Net carrier (QUIC) | mTLS, same tenant; the data path itself is open | Post-provisioned, Wi-Fi Aware on |
| `/var/lib/wendy/agent-control/agent.sock` | gRPC (unix socket) | None | Always; gated by `admin` entitlement |

---

## 3. Assets

| Asset | Confidentiality | Integrity | Availability |
|-------|----------------|-----------|--------------|
| Device private key (`device-key.pem`) | Critical | Critical | High |
| Provisioning state (`provisioning.json`) | High | Critical | High |
| Enrollment token (in-flight) | Critical | Critical | Medium |
| Container images | Medium | High | High |
| App volume data | Varies (app-defined) | High | High |
| WiFi credentials (NetworkManager) | High | Medium | Medium |
| Telemetry / observability data | Low | Medium | Medium |
| Agent binary | Low | Critical | High |
| Cloud CA certificate | Low | Critical | High |

---

## 4. Trust Boundaries

| Boundary | Description |
|----------|-------------|
| **TB-1** | Network perimeter — Internet / LAN to device ports |
| **TB-2** | Provisioning state — unprovisioned (no auth) vs. provisioned (mTLS) |
| **TB-3** | Container isolation — host root context vs. container `appuser` |
| **TB-4** | D-Bus proxy — container app vs. system D-Bus (xdg-dbus-proxy filtered) |
| **TB-5** | Volume scope — per-app named volume vs. shared-name volumes |
| **TB-6** | Cloud trust — device cert chain signed by Wendy CA |
| **TB-7** | Mesh membership — any same-tenant device certificate vs. the apps and host behind a Wendy Net peer |
| **TB-8** | Discovery — unauthenticated mDNS and BLE advertisements vs. the CLI, MCP server and agent that act on them |

---

## 5. Threat Actors

| Actor | Motivation | Capability |
|-------|-----------|-----------|
| **Remote unauthenticated attacker** | RCE, crypto-mining, pivot | Network access to device ports |
| **Malicious container app** | Privilege escalation, data theft, lateral movement | Runs inside container as `appuser` |
| **Compromised CLI operator** | Exfiltrate data, backdoor device | Valid mTLS client cert |
| **Physical attacker** | Key/credential theft, persistent firmware implant | Physical access to device |
| **Supply chain attacker** | Persistent backdoor at scale | Control over container registry or dependency |
| **Network attacker (MITM)** | Credential interception, session hijack | On-path between device and cloud/CLI |
| **Insider / rogue cloud operator** | Revoke certs, enumerate devices | Wendy Cloud admin access |
| **Compromised same-tenant device** | Lateral movement, mesh disruption | Valid device certificate and Wendy Net membership |
| **Radio-range attacker** | Credential capture during setup, disruption | Bluetooth or Wi-Fi Aware range, no credentials |

---

## 6. Threat Catalogue

Severity scale: **CRITICAL > HIGH > MEDIUM > LOW > INFO**

### 6.1 Spoofing

#### TM-S-01 — Unauthenticated access on pre-provisioned port
- **Severity:** CRITICAL (inherent — accepted by design with provisioning as the mitigation; see framing note)
- **Status:** 📋 Planned (additional hardening; WDY-4462)
- **Component:** Port 50051 (gRPC plaintext)
- **Description:** Unprovisioned devices use a plaintext channel by design — provisioning is the mitigation. Before provisioning completes, port 50051 accepts gRPC connections from any host on the network with no authentication. This is an intentional, documented, time-bounded state: the pre-provisioning window is warned to operators, and provisioning establishes mTLS for all subsequent communication. The `wendy tools install` flow offers provisioning during setup to minimise the window. Production deployments should use pre-enrollment at imaging time to skip the post-boot window entirely.
- **Existing mitigations:** The listener is closed when provisioning completes, and calls still open on it are cancelled 5 seconds later. Pre-enrollment at imaging time eliminates the post-boot plaintext window. State created while the port was open (apps, agent binary, drivers, trusted keys) is not removed or re-checked by enrollment (WDY-4462).
- **Recommended controls:**
  - Default to requiring pre-enrollment for production deployments (skip post-boot provisioning window).
  - At first enrollment, refuse or report pre-existing apps, non-factory images, add-ons, trusted keys or a replaced agent binary (WDY-4462).
  - Reduce services registered on the plaintext server to `ProvisioningService` only (WDY-1006, not planned).
  - If post-boot provisioning is used, bind port 50051 to localhost or a provisioning VLAN only, and enforce a short provisioning timeout with automatic shutdown.
  - Protect enrollment tokens with ECDH or TLS-bootstrapped channel in transit (WDY-1092, not planned).

#### TM-S-02 — Spoofed cloud endpoint during provisioning
- **Severity:** HIGH
- **Status:** 📋 Planned (WDY-1086)
- **Component:** Cloud gRPC dialer, pki-core
- **Description:** The cloud host is derived from CLI arguments or a config file. An attacker who can influence the config (e.g., via an evil captive portal during initial WiFi setup) could redirect the enrollment request to a rogue CA, causing the device to trust attacker-controlled certificates. On an open, unprovisioned device the first caller to enroll it names the cloud host and so chooses the device's trust anchor; this is by design, and pre-enrollment or a Closed device is the control.
- **Existing mitigations:** TLS 1.2+ is enforced for the enrollment dial on every port; plaintext requires the `WENDY_CLOUD_INSECURE` development override. CLI pins the cloud host on the first connection to a device (WDY-1149).
- **Recommended controls:**
  - Pin or hard-code the expected cloud CA in the firmware image so it cannot be overridden by config (WDY-1086).
  - Validate the cloud host against an allowlist before dialling.

#### TM-S-03 — Impersonation via stolen mTLS client certificate
- **Severity:** HIGH
- **Status:** 📋 Planned (WDY-1087, WDY-1192)
- **Component:** CLI / gRPC mTLS (port 50052)
- **Description:** A stolen or leaked certificate grants authenticated access until the certificate expires (maximum 2 years). Without revocation, the window of exposure is bounded but not eliminated. Expiry is evaluated against the device clock, so a device whose clock is behind real time accepts a certificate that has since expired (see TM-D-07).
- **Existing mitigations:** Certificates are stored in `~/.wendy/` with user-level permissions. A maximum certificate lifetime of 2 years is enforced at the TLS layer. The 2-year ceiling is a deliberate accommodation for devices that operate without internet connectivity (air-gapped or intermittently connected) and therefore cannot rely on frequent online renewal; connected deployments can use shorter lifetimes. The CLI checks every enrolled device's certificate against a saved device identity (organisation, cloud host and asset) from Cloud inventory or verified enrollment, so a cert from another org is rejected (WDY-1149). The Go agent and CLI refuse a certificate listed on an issuer-signed CRL, which they fetch, persist and accept stapled in the operator's TLS handshake; a missing or expired CRL refuses operator sessions only when the fleet sets `WENDY_CRL_GRACE`, and never device certificates or established connections (`go/internal/shared/revocation/README.md`). The Swift agent does not check CRLs.
- **Agent mTLS RPC authorization:** The Go and Swift production mTLS gRPC servers authenticate the client certificate and then apply an exact-method allowlist to device/asset identities for both unary and streaming calls. Devices may call only v1 `WendyContainerService.QueryChunks`, `QueryLayers`, `WriteChunks`, and `PrepareImage` for image staging under an admitted delivery grant, v2 `WendyBuildDeliveryService.GetDeliveryCapabilities`, `AdmitDelivery`, and `GetDeliveryStatus` to admit that grant, v2 `WendyMeshService.MeshDial` for application streams restricted by the existing running-app ingress registry, and v2 `WendySensorService.GetSensorManifest` and `StreamSensors` for sensor consumers. Swift implements the SensorLink provider; Go currently consumes that API but does not register a provider. Its two method grants are retained for implementation parity. New methods are denied by default. These calls require a provably matching tenant even with org migration enforcement disabled; incomparable legacy-org and tenant-UUID device identities are refused. User/operator identities retain existing tenant enforcement and handler-specific checks. In `WENDY_MTLS_ORG_ENFORCEMENT=grace` only, verified legacy CLI user certificates with a well-formed `wendy/user/<uid>` Common Name and no recognized identity retain user RPC access; this compatibility exception cannot establish tenant membership. It never overrides a recognized device/signer identity or a malformed claim. Other unrecognized identities, malformed identity claims, and signer identities are refused. Defaults remain strict in Go and grace in Swift.
- **Remaining authorization limits:** Image staging by a device identity requires an admitted, operator-signed delivery grant; a device cannot create or run a container through this allowlist. General service-account principals retain the existing user role defined by the certificate identity contract. Finer operator permissions and revocation remain separate work. This policy covers the production mTLS gRPC boundary, including mesh traffic forwarded to it; it does not change the pre-enrollment plaintext server or the entitled local Unix socket. The BLE management channel admits operator certificates only; device and signer certificates are refused at its handshake.
- **Recommended controls:**
  - Extend CRL enforcement to the Swift agent, deliver the staleness grace through signed desired state, and apply the grace window to mesh operator carriers (WDY-1087).
  - For connected deployments, shorten certificate lifetime with automatic renewal to reduce the exposure window; retain the longer ceiling for offline devices that cannot renew online.
  - For offline devices, require a special offline-capable, short-lived *operator* certificate to interact with the device. The operator handshake carries an OCSP-stapled revocation list, so the device can enforce revocation of operator and peer certificates without needing its own online OCSP/CRL path. This bounds the exposure of the long-lived device cert without requiring device connectivity (WDY-1087, WDY-1192).
  - Embed operator-specific permissions (scopes/roles) into developer certificates, so the agent authorizes each RPC against the caller cert's claims rather than treating any valid cert as fully privileged. This limits the blast radius of a stolen or over-broad certificate and enables privileged-operation separation (e.g. the dedicated high-privilege role for `UpdateOS` in TM-T-03).
  - Persist the latest verified time and use it as the floor for expiry checks, so a stale clock cannot extend a certificate's life.

#### TM-S-04 — Spoofed discovery announcement accepted by the CLI or MCP server
- **Severity:** HIGH
- **Status:** 📋 Planned (WDY-4465); display-string handling and the signed-out Wi-Fi path 🛠 in progress
- **Component:** CLI device picker, MCP `device_list` / `device_connect`, mDNS discovery
- **Description:** mDNS announcements are unauthenticated. Device pinning protects a name the user types, but a device chosen from a discovered list is pinned under a key taken from the announcement, so an impostor on the LAN can present a familiar name as a new, unprovisioned device and receive a plaintext connection. Announcement strings are also shown to the user and returned to AI agents through MCP.
- **Existing mitigations:** A pinned name never falls back to plaintext, and an identity mismatch stops the connection. Wi-Fi credentials need explicit consent before they go to an unverified device.
- **Recommended controls:**
  - Match discovered devices against saved pins by identity, and refuse plaintext on a match (WDY-4465).
  - Run the pin check on the MCP connect path and report verification state in MCP results (WDY-4465).
  - Sanitise announcement strings where they enter, and mark scanned entries as unverified.

#### TM-S-05 — Enrolled device without usable credentials serves the open API
- **Severity:** MEDIUM
- **Status:** 📋 Planned (WDY-4463)
- **Component:** Agent start-up, port 50051
- **Description:** The agent serves the unauthenticated plaintext API whenever its certificate or private key is not loaded, including on a device whose stored state says it is enrolled. Storage corruption or a partial restore therefore reopens an enrolled device to the LAN with its apps and data in place. No network trigger is known.
- **Existing mitigations:** Credential files are written atomically.
- **Recommended controls:**
  - Never start the open listener when stored state says enrolled; serve a recovery path only (WDY-4463).

#### TM-S-06 — Wendy Net friendly name bound from an unauthenticated announcement
- **Severity:** MEDIUM
- **Status:** 📋 Planned
- **Component:** Mesh DNS resolver
- **Description:** Org-qualified friendly names resolve from LAN announcements before the Cloud roster. A same-tenant device can announce another device's name on a LAN where the real one is absent, and apps resolving that name connect, correctly authenticated, to the wrong device.
- **Existing mitigations:** Every mesh connection authenticates the exact device principal it resolved. Short names resolve only from the signed directory and the roster.
- **Recommended controls:**
  - Make the roster and signed directory authoritative when they hold an entry; use LAN announcements only as a route hint.
  - Persist the roster so names stay bound across an offline restart.

#### TM-S-07 — Wendy Net membership outlives removal from the tenant
- **Severity:** MEDIUM
- **Status:** 📋 Planned (WDY-4470)
- **Component:** Wendy Net peer admission
- **Description:** Peers are admitted on certificate chain, tenant and validity alone; the roster is not consulted, so a device removed from the tenant keeps joining until its certificate expires. An established device link is not re-checked when the certificate that admitted it expires.
- **Existing mitigations:** Maximum certificate lifetime (TM-S-03). A device whose certificate has expired loses authorization for its own route. Operator links are bounded by certificate expiry.
- **Recommended controls:**
  - End device links at certificate expiry (WDY-4470).
  - Gate admission on the roster when a fresh one exists, with an explicit choice for offline meshes (WDY-4470).

---

### 6.2 Tampering

#### TM-T-01 — Malicious container image execution
- **Severity:** HIGH
- **Status:** 🛠 In progress (WDY-1088, Phase 1)
- **Component:** Container service, OCI registry
- **Description:** Container images are sourced from a user-supplied registry. There is no image signature verification. A compromised image or a MITM between the registry and the device could result in execution of malicious code inside a container.
- **Existing mitigations:** Containers run as `appuser` (UID 1000) with namespace isolation and capability dropping. Baseline seccomp profile restricts dangerous syscalls (WDY-1012).
- **Recommended controls:**
  - Enforce OCI image signature verification (Cosign / Notary v2) before `RunContainer` (WDY-1088).
  - Pin images by digest (SHA256) in deployment manifests.

#### TM-T-02 — Agent binary tampering via `UpdateAgent`
- **Severity:** HIGH
- **Status:** 🛠 In progress (WDY-1005, WDY-1089, Phase 1)
- **Component:** `UpdateAgent` RPC, unattended agent updater, online update
- **Description:** `UpdateAgent` accepts a client-streamed binary whose SHA-256 is optional. The unattended updater installs the latest published release after checking only the digest published with it, and the online update checks a checksum served from the same origin as the binary. None of the three verifies a signature: the verifier is built in but stays disabled until a signing key is embedded, and nothing checks the signatures that release files from `main` carry (see `security/VERIFICATION.md`). Whoever can publish to the release channel, or call the RPC, can therefore run a binary as the agent.
- **Existing mitigations:** SHA-256 verification against the publishing channel, mTLS required for the RPC. A new agent runs on trial and is rolled back unless a remote client reaches it.
- **Recommended controls:**
  - Verify the release signature against a pinned public key embedded in the current binary (WDY-1089).
  - Require the update URL to match an allowlisted domain.
  - Enforce that only binaries issued by Wendy's build pipeline are accepted (e.g., sigstore transparency log).

#### TM-T-03 — OS artifact tampering (`UpdateOS`)
- **Severity:** HIGH
- **Status:** 🛠 In progress (WDY-1090, Phase 1)
- **Component:** `UpdateOS` RPC, `wendyos-update`
- **Description:** OS updates are delivered by the in-house `wendyos-update` tool, which has replaced Mender. The artifact source is supplied to the RPC; until artifact code-signing is enforced, a MITM or DNS attack against the download path could deliver a malicious OS image.
- **Existing mitigations:** OS delivery now runs through the in-house `wendyos-update` tool (deployed), replacing Mender and its optional-per-deployment signature model.
- **Recommended controls:**
  - Enforce HTTPS-only artifact downloads with strict TLS validation (WDY-1090).
  - Verify an OS artifact code signature against a pinned key before install. This is being delivered as part of a coordinated code-signing rollout, alongside `wendy-agent` binary signing (TM-T-02) and cosign image-signature verification for containers (TM-T-01).
  - Restrict `UpdateOS` to callers with a dedicated high-privilege role (separate from regular operator cert).

#### TM-T-04 — Volume data tampering between containers
- **Severity:** MEDIUM
- **Status:** 📋 Planned
- **Component:** Volume entitlement (`persist`)
- **Description:** Volumes are scoped by name, not by app identity. Two apps with the same `persist` name share data. A malicious or compromised app could corrupt or exfiltrate data belonging to another app sharing the same volume name.
- **Existing mitigations:** Volume access requires an explicit entitlement declaration.
- **Recommended controls:**
  - Namespace volumes by a unique app identifier (not just user-supplied name) by default.
  - Document the sharing model explicitly; require explicit opt-in for cross-app sharing.

### Software Bill of Materials & provenance

Releases include SPDX SBOMs for each shipped binary plus Swift and whole-repo
source SBOMs, and Sigstore-backed SLSA build provenance and SBOM attestations.
See `security/VERIFICATION.md` for verification steps.

---

### 6.3 Repudiation

#### TM-R-01 — Insufficient audit trail for privileged operations
- **Severity:** MEDIUM
- **Status:** 📋 Planned (WDY-1096, Phase 3)
- **Component:** Agent RPC handlers
- **Description:** There is no structured audit log for privileged operations (RunContainer, UpdateOS, UpdateAgent, WiFi credential changes). If an incident occurs, it may be impossible to determine which authenticated principal performed a given action.
- **Existing mitigations:** Logs are written to stdout/journald; debug logs via `WENDY_DEBUG`.
- **Recommended controls:**
  - Emit a structured, tamper-evident audit event for every state-changing RPC, including: timestamp, RPC name, caller certificate CN, parameters (sanitised), and outcome (WDY-1096).
  - Forward audit events to a remote log sink that the device cannot modify.

---

### 6.4 Information Disclosure

#### TM-I-01 — OTEL receivers accept unauthenticated data from any source
- **Severity:** MEDIUM
- **Status:** 📋 Planned
- **Component:** OTEL gRPC (4317), OTEL HTTP (4318)
- **Description:** OpenTelemetry receivers listen on loopback only (`127.0.0.1` and `[::1]`) with no authentication. Any local process can submit arbitrary logs, metrics, and traces, polluting the telemetry stream with false data or extracting device observability data.
- **Existing mitigations:** Receivers are bound to loopback interfaces only (both IPv4 and IPv6); remote network access is blocked.
- **Recommended controls:**
  - Require mTLS or a bearer token for OTEL submissions from local sources.

#### TM-I-02 — Private key at rest in `/etc/wendy-agent/`
- **Severity:** HIGH
- **Status:** 🛠 In progress (HSM/TPM-backed root of trust)
- **Component:** Provisioning state, key material
- **Description:** The device private key (`device-key.pem`) and full provisioning state (including cert PEM) are stored in `/etc/wendy-agent/` at mode 0o600. Root access to the device (e.g., via physical UART, compromised container escape, or OS vulnerability) directly exposes the key.
- **Existing mitigations:** Files are mode 0o600, root-owned. The config partition copy is deleted after first boot.
- **Recommended controls:**
  - Use a hardware security module (HSM) or Trusted Platform Module (TPM) to protect the private key; only the agent process can exercise the key.
  - If HSM/TPM is unavailable, store the key in the kernel keyring (non-exportable) rather than a plain file.

#### TM-I-03 — Enrollment token intercepted in transit
- **Severity:** HIGH
- **Status:** 📋 Planned (WDY-4464)
- **Component:** Provisioning flow, plaintext port 50051, BLE setup channel
- **Description:** The CLI sends the enrollment token to the device over the pre-provisioning plaintext gRPC channel. An on-path attacker on the same network segment can intercept the token and enroll a different device in the same org. The ACME enrollment credential travels the same way. Nearby (Bluetooth) setup encrypts its channel but does not authenticate the device, so an impostor in radio range can receive the Wi-Fi password and the enrollment credential.
- **Existing mitigations:** The token is single-use (invalidated after first use on cloud side). Pre-enrollment at imaging time eliminates the in-transit token exposure window entirely.
- **Recommended controls:**
  - Confirm enrollment tokens are single-use and short-lived (< 15 minutes) at the cloud.
  - For post-boot provisioning, use a provisioning-time ECDH key exchange to protect the token in transit even over plaintext gRPC, or move provisioning to a TLS-bootstrapped channel (WDY-1092, not planned).
  - Authenticate the setup exchange with a per-device code from the label or QR, used in a PAKE (WDY-4464, WDY-4125).

#### TM-I-04 — BLE command interception and replay
- **Severity:** MEDIUM
- **Status:** 📋 Planned (WDY-1098, Phase 3)
- **Component:** BLE L2CAP stack
- **Description:** Before provisioning, the BLE setup channel accepts Wi-Fi and enrollment commands over an encrypted but unauthenticated exchange (see TM-I-03). After provisioning, the management channel is TLS with an operator certificate, and TLS records cannot be replayed. Advertisements carry the hostname in clear and, with Wendy Net on, the tenant UUID; the advertised service differs between provisioned and unprovisioned devices.
- **Existing mitigations:** Post-provisioning mTLS provides authentication and encryption. Device and signer certificates are refused at the management handshake, and resumed sessions re-run the operator check. The setup channel is not started on provisioned or Closed devices. Server certificate verification with org ID matching prevents MITM attacks from devices in other organizations. SPKI pinning (trust-on-first-use) provides additional protection: the first BLE connection pins the device's certificate fingerprint, and subsequent connections verify the fingerprint matches.
- **Recommended controls:**
  - Disable session tickets on BLE channels as optional hardening (WDY-1098).
  - Advertise a rotating tenant-derived value instead of the tenant UUID, and drop the hostname from the management advertisement.

#### TM-I-05 — Container escape exposing host filesystem
- **Severity:** MEDIUM
- **Status:** ✅ Mitigated (WDY-1012)
- **Component:** Container runtime, capability set
- **Description:** Containers are granted a broad capability set when device entitlements are enabled (including `CAP_SYS_PTRACE`, `CAP_SYS_CHROOT`, `CAP_NET_ADMIN`). A container vulnerability combined with these capabilities could allow a container escape to the host.
- **Existing mitigations:** Containers run as non-root `appuser` (UID 1000). `CAP_SYS_ADMIN` is not granted. A baseline seccomp profile is applied to all containers, blocking dangerous syscalls including `ptrace`, `unshare`, and `clone` with `CLONE_NEWUSER` (WDY-1012). `CAP_NET_ADMIN` is no longer granted by host networking alone; it requires a separate explicit entitlement (WDY-1094). Note: full user-namespace UID remapping (container root → high host UID) is not yet implemented (WDY-1011, 📋 Planned), so the seccomp `CLONE_NEWUSER` block is the current primary defense against userns-based escapes.
- **Recommended controls:**
  - Audit each entitlement's capability grants; remove `CAP_SYS_PTRACE` and `CAP_SYS_CHROOT` unless specifically required.
  - Enable AppArmor or SELinux profiles for containers.

---

### 6.5 Denial of Service

#### TM-D-01 — Resource exhaustion via unauthenticated OTEL receivers
- **Severity:** MEDIUM
- **Status:** 📋 Planned
- **Component:** OTEL gRPC/HTTP receivers
- **Description:** Unauthenticated OTEL endpoints on ports 4317/4318 accept arbitrary payloads. A local process could flood the device with telemetry data, exhausting memory or CPU.
- **Existing mitigations:** Telemetry is buffered to rotating segment files capped at 100 MB by default. Receivers are bound to loopback only, so remote network attackers cannot reach them.
- **Recommended controls:**
  - Apply rate limiting and maximum payload size to OTEL receivers.

#### TM-D-02 — Container resource exhaustion
- **Severity:** MEDIUM
- **Status:** ✅ Mitigated (WDY-1101)
- **Component:** Container service, cgroup limits
- **Description:** If a container's `wendy.json` does not declare CPU/memory limits, it runs without resource constraints. A runaway or malicious container can starve the host and other containers.
- **Existing mitigations:** A default PID limit (4096) is applied to every container regardless of manifest declarations, providing a fork-bomb / runaway-task guard (WDY-1101). CPU and memory limits are applied when declared in the app manifest.
- **Recommended controls:**
  - Apply conservative default CPU and memory limits for all containers when not declared (WDY-1729, coordination required for backward compatibility).
  - Alert (via telemetry) when container resource usage approaches limits.

#### TM-D-03 — Tunnel broker reconnection flood
- **Severity:** LOW
- **Status:** 📋 Planned
- **Component:** Cloud relay client
- **Description:** The cloud relay client retries with exponential backoff and no jitter. If the broker is unreachable (e.g., intentional disruption), repeated connection attempts could produce unnecessary traffic and battery drain on constrained devices, and a fleet reconnects in step.
- **Existing mitigations:** Exponential backoff from 1 second to a maximum interval of 60 seconds.
- **Recommended controls:**
  - Cap total retry attempts over a configurable window before alerting or entering a degraded-mode sleep.
  - Add jitter to the reconnect delay.

#### TM-D-04 — Unbounded work in certificate path building before authentication
- **Severity:** MEDIUM
- **Status:** ✅ Mitigated
- **Component:** Peer certificate verifier (mTLS gRPC, registry, BLE management, Wendy Net)
- **Description:** The verifier used for post-quantum certificate chains builds a path through issuer certificates supplied by the peer, and runs during the TLS handshake before the peer has proved possession of a key. Without a bound on signature checks, a peer can make one handshake disproportionately expensive for the device.
- **Existing mitigations:** At most 32 peer certificates, a path depth of 8 and 15 signature checks per chain are accepted.

#### TM-D-05 — Unauthenticated peers holding handshake capacity
- **Severity:** MEDIUM
- **Status:** 🛠 In progress (BLE management channel); 📋 Planned (Wendy Net link setup)
- **Component:** BLE management channel, Wendy Net LAN listeners, gRPC servers, timestamp relays
- **Description:** Several listeners admit a connection before authentication and bound it loosely or not at all. The BLE management channel has no handshake deadline or connection cap. The Wendy Net LAN listeners share small admission pools between pending and established links, so idle unauthenticated connections can keep new mesh links from forming. The gRPC servers set no stream or connection limits. The unauthenticated timestamp relays (LAN and BLE) have few slots that any peer can hold.
- **Existing mitigations:** Established mesh links are unaffected. The BLE setup channel has slot and deadline limits.
- **Recommended controls:**
  - Give every pre-authentication handshake a deadline and a cap that is separate from established sessions, with a per-source limit.
  - Serve the timestamp relay only inside an authenticated stream.

#### TM-D-06 — One Wendy Net member degrading the mesh for all
- **Severity:** MEDIUM
- **Status:** 🛠 In progress (WDY-4469)
- **Component:** Mesh directory, service catalog, mesh DNS
- **Description:** Malformed or conflicting input from a single member, or from one app container, is in places charged to honest state: one service record the catalog rejects stops DNS-SD projection for every app, and mesh DNS allocates a permanent address for any well-formed device name it is asked about until the pool is exhausted.
- **Existing mitigations:** Manifests are signed and content-addressed, and a member can publish only under its own identity. A conflicting manifest revision is discarded without closing the link that relayed it.
- **Recommended controls:**
  - Skip an invalid remote record, and allocate addresses only for known devices (WDY-4469).

#### TM-D-07 — Device clock moved or left behind
- **Severity:** LOW
- **Status:** 📋 Planned
- **Component:** Time sync, certificate validation
- **Description:** A relayed time proof signed by a single pinned Roughtime server steps the clock forward with no upper bound; a wrong far-future proof leaves every certificate expired until the device is reflashed. In the other direction, a device whose clock is behind accepts certificates that have since expired (TM-S-03). The agent never steps the clock backward.
- **Existing mitigations:** Relayed proofs must carry a valid signature from a pinned server. A floor at the device certificate's issue time covers not-yet-valid failures after a cold boot.
- **Recommended controls:**
  - Require two agreeing servers for relayed proofs and cap a single forward step.
  - Persist the latest verified time and use it as the floor for expiry checks.

---

### 6.6 Elevation of Privilege

#### TM-E-01 — Container escape via D-Bus proxy bypass
- **Severity:** HIGH
- **Status:** ✅ Mitigated (WDY-1093)
- **Component:** D-Bus sandboxing (xdg-dbus-proxy)
- **Description:** xdg-dbus-proxy is used to filter container D-Bus access to the entitlement-allowed methods only. If xdg-dbus-proxy is not installed, a container with the `bluetooth` entitlement could call any D-Bus method on the system bus (e.g., NetworkManager, systemd).
- **Existing mitigations:** Container start is refused with a hard error when a D-Bus entitlement is declared and `xdg-dbus-proxy` is absent — there is no silent unfiltered fallback (WDY-1093). When the proxy is unavailable, the raw host D-Bus socket is never mounted into the container.
- **Recommended controls:**
  - Ensure `xdg-dbus-proxy` is included in all production OS images as a required dependency.

#### TM-E-02 — Privilege escalation via writable containerd socket
- **Severity:** MEDIUM
- **Status:** ✅ Mitigated (WDY-1102)
- **Component:** containerd socket `/run/containerd/containerd.sock`
- **Description:** The agent accesses containerd with root privileges. If a container can write to the containerd socket (e.g., via a path traversal or misbound mount), it can spawn privileged containers or modify host namespaces.
- **Existing mitigations:** containerd socket is not mounted into containers. Any bind mount whose source resolves into `/run/containerd` or `/var/run/containerd` is explicitly denied in the container spec builder (WDY-1102).
- **Recommended controls:**
  - Periodically audit container specs for bind mounts to sensitive host paths.

#### TM-E-03 — Escalation via `CAP_NET_ADMIN` in host-networked containers
- **Severity:** HIGH
- **Status:** ✅ Mitigated (WDY-1094)
- **Component:** Network entitlement (`host`), capabilities
- **Description:** Host-networked containers previously received `CAP_NET_ADMIN`. Combined with host networking, a container can reconfigure host network interfaces, add routing rules, intercept traffic, or disrupt connectivity for the device.
- **Existing mitigations:** Host networking requires explicit `network: host` entitlement. `CAP_NET_ADMIN` is no longer granted by host networking alone; it requires a separate explicit entitlement declaration (WDY-1094). This separates network visibility from the capability to reconfigure the network.
- **Recommended controls:**
  - Document `network: host` combined with explicit `CAP_NET_ADMIN` as a high-risk combination requiring reviewer sign-off.

#### TM-E-04 — Wendy Net peer traffic reaching host services
- **Severity:** HIGH
- **Status:** 📋 Planned (WDY-4467)
- **Component:** Wendy Net peer interfaces
- **Description:** Traffic from an admitted peer is delivered to the host with no ingress or source-address filter. Any same-tenant device can reach services the host binds on all addresses, which bypasses the running-app ingress registry, and can send packets that claim another peer's mesh address.
- **Existing mitigations:** Peers are authenticated same-tenant devices. Application and management sessions run their own mTLS. Mesh routes are authorized by signed manifests.
- **Recommended controls:**
  - Filter input on peer interfaces to the mesh session ports, and drop sources that fail a reverse-path check (WDY-4467).

#### TM-E-05 — Wi-Fi Aware data interface reachable from radio range
- **Severity:** HIGH (pending an OS image check)
- **Status:** 📋 Planned (WDY-4466)
- **Component:** Wi-Fi Aware carrier
- **Description:** Wi-Fi Aware data paths are opened without link security, and the agent installs no filter on the data interface. A radio peer that the mesh handshake refuses may still have IP reachability to the host while the data path is up. Whether the OS image restricts the interface is not established in this repository.
- **Existing mitigations:** The mesh carrier on top is mTLS; a peer without a tenant certificate gets no mesh link.
- **Recommended controls:**
  - Accept only the mesh carrier port on the data interface (WDY-4466).

#### TM-E-06 — Internet sharing as a path into the donor's network
- **Severity:** MEDIUM
- **Status:** 📋 Planned (WDY-4468)
- **Component:** Wendy Net Internet sharing
- **Description:** A device that shares its uplink (off by default) forwards borrower traffic to private address ranges as well as the Internet. Any same-tenant device can take a lease, and so reach hosts on the donor's local network with the donor's address.
- **Existing mitigations:** Sharing requires an operator to enable it. Loopback, link-local and mesh ranges are rejected.
- **Recommended controls:**
  - Reject private and carrier-grade NAT ranges and the uplink's connected prefixes; consider a borrower allowlist (WDY-4468).

#### TM-E-07 — Cloud-authorized relay tunnels to loopback services
- **Severity:** MEDIUM
- **Status:** 📋 Planned
- **Component:** Cloud relay
- **Description:** A relay session can target any TCP or UDP port on the device's loopback address, and a Cloud-signed grant is the only authorization the device checks. Compromise of grant signing would expose every loopback-only service on enrolled devices. A TCP port forward from a current CLI runs inside operator mTLS between the CLI and the device. UDP tunnels, and TCP tunnels opened without that handshake, are not end-to-end protected, so the broker sees their contents; agent, app and SSH sessions carry their own end-to-end protection.
- **Existing mitigations:** Grants are short-lived and bound to the device key and presence lease, and the broker cannot forge them. The destination host is fixed to loopback.
- **Recommended controls:**
  - Add a device-side allowlist of tunnelable services, and require an operator-signed request for anything outside it.
  - Pin the trust for the grant verification keys.

---

## 7. Roadmap Hardening (Planned & In Progress)

Cross-cutting hardening not yet fully shipped (per-threat hardening is tracked in the catalogue above):

- **Codesigning, PKI, and certificate improvements — 🛠 in progress, targeted for Q3 2026.** This cluster includes cosign image-signature verification (TM-T-01), `wendy-agent` binary signing (TM-T-02), OS artifact signing (TM-T-03), cloud-CA pinning (TM-S-02), certificate revocation via OCSP/CRL with OCSP-stapled offline operator certificates (TM-S-03), and operator-specific permissions embedded in developer certificates (TM-S-03, 🛠 in progress).
- **Physical tamper-resistance of the hardware platform:**
  - 🛠 In progress: hardware-backed protection of key material (HSM/TPM) establishing a root of trust, so the device private key cannot be extracted via physical access — see TM-I-02.
  - 📋 Planned: on supported platforms, **fuse burning** (one-time-programmable eFuses) to lock secure-boot configuration and anchor the boot chain so an attacker with physical access cannot flash unsigned firmware or downgrade the bootloader.

---

## 8. Out of Scope

- Wendy Cloud backend infrastructure (separate threat model)
- Upstream containerd / Linux kernel vulnerabilities
- End-user devices running the `wendy` CLI (treated as a trusted principal once cert is issued)

---

## 9. Review Schedule

This threat model should be reviewed and updated:
- When a new external-facing service or protocol is added.
- When the provisioning flow changes.
- When container entitlements are added or modified.
- At minimum, every 6 months.

Last reviewed: 2026-12-03
