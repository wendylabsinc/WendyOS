# Inference: Thor pilot + central OpenWebUI preparation

One `sh.wendy.inference` Wendy app serves the cached Qwen3-Coder-30B-A3B-Instruct
Q4_K_M through llama.cpp. OpenWebUI supplies the human UI and user API keys;
Pi uses its OpenAI-compatible API. The approved Dev Thor pilot is separate
from the central service, whose integration blockers remain. No GCP, Auth,
Cloud forwarding, Agent restart or OS change is included.
Run commands from `Examples/Inference/` unless a different directory is named.

**Bounded Dev Thor pilot authorized on 2026-11-10 after Scout wrapped up.**
The current go covers the Agent pin file correction, model app, five identical
probe starts unloaded / loaded idle / unloaded again, and minimal model readiness.
Ask before further work. Do not run the updater, reboot, restart Agent, change
OS/power/enrollment, expose LAN ports, add forwarding or use another device.
The updater reads `/etc/default/wendy-agent`; its requested pin is
`WENDYOS_AGENT_VERSION=2026.11.10-062304`. File readback is distinct from updater
behavior, which must wait for a future unrelated boot journal.
The Nano example is superseded; no Nano work remains in this example.

## What is runnable, and what is blocked

| Part | Prepared behavior | Remaining live evidence |
| --- | --- | --- |
| Thor app | Pinned runtime, fixed cached weights, OpenAI `/v1`, loopback port 18090, one 8192-token slot | Bounded pilot below; broader quality, cancellation/contention and Pi acceptance remain pending |
| OpenWebUI | Pinned slim image, CPU-only Compose config, SQLite volume, public-PKCE settings, user API keys | Startup deliberately exits 2 until the real integrations below exist |
| Pi | Pinned 0.73.1; isolated profile and one synthetic tool, including tool result → final model completion | Real Pi → OpenWebUI → Wendy Cloud → Thor run |
| Acceptance | `e2e.py` records the blockers before network/device access | No LAN substitution, fake connector or user-supplied `cloud=true` proof |

Three integration gaps keep central service readiness **blocked**:

1. **Wendy Auth SSO compatibility/policy.** Wendy interactive clients use token
   auth `none`, mandatory PKCE S256, default DPoP binding and optional per-client
   PAR. Auth already supports explicit per-client `dpopBound=false` and ES256
   signing. For this dedicated **app-login** client, that may provide a
   configuration-only route **if the Auth owner confirms the scoped policy**,
   followed by real login, refresh, UserInfo, claims and signature tests. No
   weakening has been selected or applied. Otherwise stock OpenWebUI/Authlib
   needs compatibility work for Wendy's DPoP code/refresh/UserInfo flow and
   ML-DSA-65/AKP signatures. PAR must work if the registered client requires it.
   Keep startup blocked until one reviewed route is real; do not silently
   disable DPoP/PAR, invent a client secret or bypass authentication. This
   app-only policy choice does not relax key-bound Cloud machine identity.
2. **Unattended Wendy service identity/admission.** Current PKI refuses a service
   principal's `create_tunnel` for Thor (only `create_lite_tunnel` is allowed).
   CLI service-account login is token-only; the relay signer needs a certificate.
   A scoped service-certificate bootstrap and admission implementation is needed.
   OpenWebUI user API keys are not that machine identity. No human profile or
   GCP service-account key may stand in for it.
3. **Endpoint mTLS inside the relay.** Generic app forwarding carries plaintext
   application bytes through the broker. AAA §5.8 requires endpoint mTLS; the
   narrow Companion exception does not cover OpenWebUI. No Auth, PKI or Cloud
   implementation changes are included here.

Once a genuine connector exists, retain its authenticated session/client logs
and inspect the effective wiring to prove the exact Dev Thor and `tcp-18090`
were used. This is acceptance evidence to collect, not a new attestation API.
The current gates cannot be bypassed by environment variables or a route JSON.

Source snapshot: [Wendy Auth client defaults](https://github.com/wendylabsinc/wendy-auth/blob/edc5a6621b31e4d5300cf1c145a5b76867218300/Sources/AuthServer/API/ClientAPIEndpoint.swift#L93-L123),
[DPoP redemption](https://github.com/wendylabsinc/wendy-auth/blob/edc5a6621b31e4d5300cf1c145a5b76867218300/Sources/AuthServer/Endpoints/TokenEndpoint.swift#L344-L372),
[PKI tunnel admission](https://github.com/wendylabsinc/pki-core/blob/9a1836d38b0e5772b99098b9ecdd06f9150ecf62/internal/fabric/tunnel_attestation_handler.go#L159-L165),
[OpenWebUI v0.13.3 OAuth](https://github.com/open-webui/open-webui/blob/b0e6098e940942281d9c83f3529ea117287a3a22/backend/open_webui/utils/oauth.py),
[Authlib 1.7.2 redirect flow](https://github.com/authlib/authlib/blob/v1.7.2/authlib/integrations/base_client/async_app.py#L93).
AAA v0.25 remains authoritative at the Cloud/Auth/PKI boundaries.

## Read-only Auth and Cloud findings

The Dev issuer is `https://auth.dev.wendy.sh/realms/APPROVED-TENANT-REALM`.
Append these paths to that issuer (the placeholder realm must be selected by
its owner, never guessed):

| Purpose | Path |
| --- | --- |
| OIDC discovery | `/.well-known/openid-configuration` |
| Authorize / token | `/authorize` · `/oauth2/token` |
| UserInfo / JWKS | `/userinfo` · `/.well-known/jwks.json` |
| PAR / revoke / logout | `/par` · `/oauth2/revoke` · `/oauth2/logout` |

Public Dev/system discovery returned HTTP 200 on 2026-11-09 and advertises
`none`/`tls_client_auth`, S256 and optional PAR, but empty system scopes; this
is metadata evidence only, not a configured tenant client or a successful SSO
run. Registration is the authenticated console API, not a discovery-advertised
client-secret/DCR flow. Human tokens carry `email` under the email scope and
`name` under profile; refresh rotates and retains any DPoP key binding.

Current Cloud generic `tcp-N` forwards to the device's `127.0.0.1:N`. Admission
requires `tunnel:connect` and device-access entries. It has **no per-port
allowlist or app-registry requirement**; registering the Inference app does not
itself narrow tunnel authority to its port. Grants allow admission within ≤60s;
relay lifetime defaults to 1800s and is capped at 3600s. An unattended connector
needs tested renewal/reconnect and owner-reviewed device/authority scope. These
are source findings, not an executed Inference tunnel. The service-principal
and inner-mTLS blockers above remain; no Cloud forwarding configuration changed.

## Thor app and model custody

`pins.json` records the Dev asset and the publisher's exact model bytes/digest.
The [publisher metadata](https://huggingface.co/api/models/unsloth/Qwen3-Coder-30B-A3B-Instruct-GGUF/revision/b17cb02dd882d5b6ab62fc777ad2995f19668350?blobs=true)
matches the handed-off cached file: **18,556,689,568 bytes**, SHA-256
`fadc3e5f8d42bf7e894a785b05082e47daee4df26680389817e2093056f088ad`.
There is no model download in either the image or startup path.

The Dockerfile reuses the Thor-proven Ollama `0.40.14` image by digest and runs
its `/usr/lib/ollama/llama-server` directly. CUDA 13 libraries use the same
runtime paths as the prior Thor experiment. Its real ARM64 binary (`0.8.0-dev`, commit `39febd2ad`)'s `--help`
was checked locally for the flags used here. The 2026-11-10 pilot also loaded
these weights on Thor, observed its CUDA backend/GPU allocation and completed
two tiny requests. Exact offloaded-layer count was not emitted by these logs;
`--n-gpu-layers 99` is the requested setting, not a verified count.

Serving uses one slot, 8192 context tokens, 1024 default output tokens, eight
CPU threads, no RAM prompt cache, and no context shifting. Clients can override
the default output count; context/slot limits remain fixed. A 48 GiB cgroup
ceiling is a starting budget, not proof that all Jetson GPU memory is accounted
there. Measure whole-device memory alongside container memory. The API is for
trusted synthetic pilot clients; there is no custom gateway or scheduler.

Only `inference-models` is mounted at `/models`. The runtime verifies a regular,
non-symlink model file's size and SHA-256 before starting, and aborts on missing
or corrupt weights. It never mounts Scout's state, credentials or history.
`healthcheck.py` checks actual `/health` readiness **and** the expected model
alias at `/v1/models`; it exits nonzero for loading, wrong model or HTTP errors.
Readiness and diagnostic requests reject HTTP redirects, so an origin change
cannot forward their model/user keys. Configure the final approved origin.
The Docker healthcheck declares this probe. A detached Wendy deployment alone
is not health evidence; verify the API and logs separately.

After renewed clearance **and explicit deployment/import go**, the operator can
import only the named cached file through Wendy's authenticated host shell:

```sh
python3 custody.py --live-import --clearance-reference 'THE-ACTUAL-DECISION-RECORD' --output /tmp/inference-custody-1
```

This stages three small Python/config files in a host temporary directory,
then copies the one cached file into `/var/lib/wendy/volumes/inference-models/`.
The source is read-only; the Coder-Next/Flash shards and all Scout state remain
untouched. The destination is published only after full digest verification.
Existing destination weights are verified and reused. A pre-existing partial
file is refused and preserved. The wrapper requires both CLI success and the
exact importer JSON receipt/digest; exit zero with EOF/empty output cannot pass.
It needs Python 3 on the Thor host (verified in the 2026-11-10 pilot); it never
installs anything.
The 900-second subprocess deadline preserves partial stdout/stderr and a
failed `result.json` on timeout, with the remote outcome explicitly unknown.
On failure reconcile the owned destination before retrying. Do not delete other
models or Scout's volume.

An authorized app deployment uses this exact selector, never a saved default/name.
The same-device remote build uses the existing enabled builder; do not enable or
reconfigure one implicitly. Local Apple Container is an alternative where already
available. Image transfer/build time is separate from the start trials:

```sh
export PILOT_DEVICE=cloud://api.dev.wendy.sh:443/tenant/45daaa8d-c04a-44b7-929e-b70aa6c124b9/asset/5f834335-6318-4dbd-963a-2dcadae07591
export INFERENCE_API_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
# Existing enabled build-host role + BuildKit on this same authorized Thor:
wendy --device "$PILOT_DEVICE" --json device build-host status
wendy --device "$PILOT_DEVICE" --json run --prefix . --build-type docker --build-host="$PILOT_DEVICE" --deploy --no-restart --skip-cloud-registration --env "INFERENCE_API_KEY=$INFERENCE_API_KEY"
# --deploy prepares the image/container without loading the model.
wendy --device "$PILOT_DEVICE" --json device apps start sh.wendy.inference --detach
```

`--detach` sets the saved restart policy to unless-stopped; explicit app stop
disables that policy. The bounded pilot ends with the model stopped.

Keep that dedicated model key private; never reuse an operator/Cloud credential.
It is stored in a mode-0600 transient file for llama-server; the container's
configured environment is still visible to device operators. The endpoint
binds `127.0.0.1:18090`. Generic Cloud `tcp-18090` targets that device loopback
port, but the missing service-identity/mTLS pieces prohibit treating the
current plaintext forwarder as the intended central connection. No HTTP
entitlement, public forwarding registration, LAN or VPN fallback is added.
Preserve WendyNotify, enrollment, Agent/OS, other model files and 70W mode.

## Bounded Thor pilot, 2026-11-10

The Dev identity was checked before the first mutation. `/etc/default/wendy-agent`
was absent; the requested one-line pin was created atomically and read back.
The existing `/data/etc/default/wendy-agent` stayed byte-identical. No updater,
Agent restart, reboot, power/OS/enrollment change or unrelated app stop occurred.
Updater behavior remains unverified until a future unrelated boot journal.

The custody receipt verified the exact 18,556,689,568-byte file and SHA256 above;
the Scout source and other models were preserved. On the existing enabled Thor
BuildKit, probe build/deploy took 13.56s and model build/deploy took 46.26s. Both
were prepared with `--deploy` before the baseline. These are distinct from the
repeated task starts below. There was no local container builder on this Mac.

[The lightweight probe](probe/README.md) uses the same preloaded image, resources,
loopback observer and start/stop procedure for all three phases. Each row is five
starts of an existing deployed container task, not five full deploy/create runs.

| Model state | Starts | Client ready median (range), s | Agent start median (range), ms | Agent new-task median, ms | Min available RAM, GiB |
| --- | --- | --- | --- | --- | --- |
| Unloaded | 5 | 4.223 (4.173–4.347) | 47.01 (46.62–55.01) | 32.39 | 119.33 |
| Loaded idle | 5 | 4.223 (4.122–4.536) | 32.31 (30.67–33.32) | 21.59 | 100.72 |
| Unloaded recovery | 5 | 4.184 (4.174–4.264) | 46.77 (46.22–49.85) | 31.71 | 119.40 |

First starts (client / Agent) were 4.347s / 55.01ms initially,
4.223s / 33.32ms loaded, and 4.174s / 48.36ms in recovery. The other four
starts in each phase reused the same preloaded image; individual trials are
retained in the evidence. These measurements did not reproduce the earlier
128.6s runtime-task creation delay, and do not establish a general bound.

Each trial retained a fresh instance UUID, CLI exit/status, resource samples and
one matching Agent `container_name`/timestamp event. Client timing includes
Cloud/CLI admission plus observer return latency. Agent timing measures the
server's container-start work; it does not include model loading. All 15 trials
passed, with no start failures/timeouts. No caches, power settings or host tools
were changed between phases. PSI files were unavailable; CPU/iowait and disk
counter deltas are proxies, and RAM minima are sampled, not absolute peaks.

The model's own Agent start took 0.337s (new task 0.303s). Actual model readiness
arrived about 59.2s after that event, including SHA verification and runtime load.
Real `/health` and `/v1/models` checks passed; an invalid key returned 401. The
first `17 + 25` request returned exactly `42` in 35.351s (24 prompt/3 completion
tokens). Repeating it returned `42` in 0.098s, with **23 prompt tokens cached**
and server-reported decode 57.6 tokens/s. This proves a tiny warm round trip,
not general quality or uncached warm latency, which remains unmeasured. Logs
reported one 8192-token slot;
`/proc` showed the CUDA 13 backend and NVIDIA reported 18,560 MiB for the llama
process. Exact full-layer offload remains unverified at this log verbosity.

An additional in-container healthcheck invocation failed because nerdctl's
prefix lookup matched both `sh.wendy.inference` and `.probe`. The failed
diagnostic is retained; it is not a healthcheck pass or a server failure. The
independent real HTTP/alias/auth/completion evidence above establishes readiness.
The model was not reloaded merely to repeat this diagnostic.

Final state: the model app stopped with its definition/image and inference-owned
weights retained; the own probe removed after its final stop; both ports refused,
no GPU compute process,
and WendyNotify preserved. No LAN/public listener or forwarding was added.
Pi, broad quality, cancellation/contention and central SSO/Cloud acceptance stay
pending; the current authorization ends at this bounded pilot.

Raw commands, observer/driver sources, CLI receipts, process/GPU snapshots,
Agent journal and per-trial `summary.json` are retained outside the product tree
in `spaces/inference/evidence/thor-pilot-20261110T175958Z/`. The API key is private
there and is not committed. These local operator-shell checks do not demonstrate
the missing unattended OpenWebUI-to-Cloud route.

## OpenWebUI VM configuration

`openwebui/compose.json` is standard Compose JSON. It builds a small wrapper on
[OpenWebUI v0.13.3-slim](https://github.com/open-webui/open-webui/releases/tag/v0.13.3),
pinned by the official GHCR index digest (amd64 and arm64). It contains no GPU
reservation or local inference service. Environment settings are authoritative,
local/password signup is off, OAuth-created later users start pending, and
account merging/automatic role mapping is off. Direct Connections/integrations
and user model-import/control permissions are disabled. The single connection
uses `OPENAI_API_CONFIGS` with the pinned `model_ids` allowlist; `DEFAULT_MODELS`
is only the default selection, not the restriction. **The first account becomes
admin upstream**: bootstrap only the approved owner privately before exposure.

The wrapper's preflight exits 2 with the three real integration gaps. This is
intentional: it does not launch an insecure substitute. `env.example` contains
empty values and Compose refuses missing required inputs. Configure the future
Wendy interactive client through `POST /api/realms/{realm}/clients` with approved
admin authority/CSRF, `openid email profile`, and exact
`https://APPROVED-HOST/oauth/oidc/callback`. Use the approved tenant's Dev
issuer discovery URL; live public system metadata is not a usable tenant
configuration. Email/name claims are scope-gated. No registration was performed.

Owner-selected prerequisites remain unset: **dedicated GCP project ID, billing,
region, public HTTPS hostname/certificate, firewall and maintenance/backup owner**.
A candidate is one CPU-only `e2-medium` (2 shared vCPUs/4 GiB), with the container
capped at 2 CPUs/3 GiB and SQLite on a persistent volume. Validate memory before
selecting it; no VM size or spend is approved by this file. No Cloud SQL, GPU,
VPN, load balancer or fleet is provisioned. Price the selected region's VM,
disks, IP and backups before go; no cost estimate can be finalized without it.

Use a managed OS baseline, such as Container-Optimized OS with automated
image/reboot maintenance. [COS includes Docker/containerd](https://docs.cloud.google.com/container-optimized-os/docs/concepts/features-and-benefits),
but does not promise a Compose plugin: the VM owner must provide a pinned
Compose runner or managed startup unit. The app listens on VM loopback port
8080; an approved HTTPS reverse proxy is required before public access. The
SQLite volume, stable `WEBUI_SECRET_KEY`, consistent backups and restore test
must survive redeploys. No GCP keys are used; any VM GCP permissions must be
separately scoped, never confused with Wendy's machine identity.

From `openwebui/`, a standard Compose host can validate/build the configuration:

```sh
# Supply private reviewed values; never commit .env or print resolved secrets.
cp env.example .env
docker compose -f compose.json config --quiet
docker compose -f compose.json build
# Future deployment only after all gates: `docker compose -f compose.json up -d`.
# Today this container deliberately refuses startup with exit 2.
```

[OpenWebUI SSO settings](https://docs.openwebui.com/features/authentication-access/auth/sso/)
and [environment reference](https://docs.openwebui.com/reference/env-configuration/)
are the upstream references. `OPENAI_API_BASE_URLS` must name the actual future
Cloud connector's model API, ending `/v1`; `OPENAI_API_KEYS` is the Thor model
key. This is separate from the **OpenWebUI user API key** Pi sends to
`https://APPROVED-HOST/api/chat/completions`, with Pi base URL
`https://APPROVED-HOST/api`. The allowed user-key routes are `/api/models` and
`/api/chat/completions`. A user key grants app access, not Wendy tunnel authority.

## Local checks and future acceptance

Build on the existing local Apple Container builder without reconfiguring it:

```sh
container build --platform linux/arm64 --progress plain -t wendy-inference:thor-prep .
container build --platform linux/arm64 --progress plain -t wendy-inference-openwebui:prep openwebui
PILOT_TEST_PI=/tmp/inference-pi/node_modules/.bin/pi python3 -m unittest -v test_validation.py test_preparation.py
```

For a private local Pi installation, use
`npm install --prefix /tmp/inference-pi --no-audit --no-fund @mariozechner/pi-coding-agent@0.73.1`.
The tests run real Pi against synthetic HTTP peers at both `/v1` and `/api`,
including split tool arguments, execution, replayed tool results and streamed
final JSON with a random receipt. Other checks use real local sockets/files to
reject corrupt cache/custody, empty shell success, bad health, truncated/error
SSE and a still-listening stopped-app endpoint. These are local parser/control
checks, **not** model-quality, SSO or Cloud-route results. Without the pinned
Pi executable the two Pi tests are visibly skipped, not a full pass.

Future one-Thor client acceptance command, with **separate** private model and
OpenWebUI user API keys. The real gateway keeps its own scoped service identity;
this client does not need a Wendy profile:

```sh
python3 e2e.py --cloud-url "$VERIFIED_CONNECTOR_ORIGIN" --openwebui-url "$APPROVED_WEBUI_HTTPS_ORIGIN" --pi "$PINNED_PI" --output /tmp/inference-e2e-1
```

Today it exits 2, records `blocked`/`checks: not run`, and touches no endpoint.
After the real integrations replace the gates, the prepared suite covers three
rounds of health/model identity, bad keys, malformed requests, exact extraction/
summary/small-task outputs, SSE time to first text/total duration, HTTP cancel
and slot release, competing requests, and Pi's full tool roundtrip through
OpenWebUI. It retains response request IDs/trace headers **where supplied**;
a locally generated request ID alone does not prove cross-layer propagation.
Parsed SSE frames (including partial output on failure) and Pi events remain outside the repo. Direct `validate.py`
checks always label their route `unverified_diagnostic`; passing against a LAN
or arbitrary endpoint can never establish Cloud success.

`--live-reclaim --clearance-reference THE-ACTUAL-DECISION-RECORD` additionally
stops **only `sh.wendy.inference`**, during active streaming. Run this from the
operator workstation with `--operator-config "$OPERATOR_VALIDATION_PROFILE"`.
`--live-observe` uses that same profile for optional read-only metrics. These
operator steps require renewed clearance, are separate from gateway machine
authority, and never copy a human profile to the VM. It requires stopped-app output, an interrupted client and
upstream unavailability, then captures after-stop metrics. No flag means this
live step remains pending. Scripted success still exits 3/incomplete until
human SSO, route and memory evidence are reviewed. Existing connector/session
logs plus inspected effective wiring must show the Dev asset/service; a URL
label is insufficient. No script provisions a project, logs in, mints credentials
or automatically restarts the stopped app.

## Go-live ownership and decisions

| Gate | Accountable owner / decision |
| --- | --- |
| Thor availability | Scout wrapped up; bounded Dev pilot handed off on 2026-11-10; ask before broader work |
| App, model custody and measured acceptance | Inference lane; pin/model/start measurement go received; central/Pi acceptance remains separate |
| Dedicated GCP project, HTTPS, maintenance, backup/restore and budget | Proposed VM owner Sem must accept; no provisioning authorized yet |
| DPoP/signature/PAR compatibility and client registration | Auth owner acceptance + reviewed implementation/policy; no silent downgrade |
| Service certificate/bootstrap, Thor admission and inner mTLS | Auth/PKI/Cloud owners' separately approved changes and real tests |
| Final deployment/publication and use | Konstantin; local preparation does not grant it |

Before go, reconcile all of these with real evidence:

- Confirm the exact Dev asset, Scout's renewed handoff, idle model/GPU state,
  sufficient space for the additional 18.56 GB copy, host Python, and WendyNotify.
  Preserve 70W, Agent/OS, enrollment and all unrelated apps/model shards.
- Verify the custody receipt, GPU backend and full-layer offload in logs, real
  readiness/alias, no crashes/restarts/OOM, and three unmodified quality/Pi rounds.
- Sample device and app RAM/GPU/temperature before load, loaded idle, active,
  contended and after stop, with timestamps at roughly 1s intervals during load.
  Record sampled minimum available RAM, not a claimed absolute peak. A proposed
  stop threshold is <32 GiB available or any OOM/restart; approve the operating
  budget from the actual measurements before sharing the service.
- Test Wendy Auth sign-in, email verification/claims, signature algorithm,
  refresh/logout, and denied user/key behavior in the actual central deployment.
  Bootstrap the intended first admin privately, then approve pending users/keys.
- Review actual Cloud connector identity, asset/service wiring, admission/relay
  lifetimes (admission ≤60s; relay default 1800s/max3600s), renewal/reconnect and
  inner-mTLS evidence. Test cancel/slot release and Pi cancellation/recovery.
- Reclaim only the Inference app while streaming; compare stopped state, memory,
  GPU and WendyNotify before/after. Keep the model cache for rollback.

Rollback after an authorized deployment:

```sh
wendy --device "$PILOT_DEVICE" --json device apps stop sh.wendy.inference
```

Then independently verify the app state,
GPU/memory and unrelated apps. Remove only that app/container if desired; do not
use `--delete-volumes` or erase retained weights. On the VM stop OpenWebUI,
preserve SQLite/secrets for a verified restore, and separately revoke its scoped
service credential/user keys as appropriate. The bounded Thor pilot stops its
Inference apps after measurement; no central VM/Cloud rollback has run.
