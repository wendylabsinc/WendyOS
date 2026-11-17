# PAIR on a local Wendy network

Pilot configuration for one Wendy gateway and one Thor worker. The gateway
runs PAIR without a model; the worker runs PAIR and a model in Ollama. Linux
image builds, LAN pairing and GPU-backed inference through the gateway's
loopback OpenAI-compatible API passed the bounded hardware checks below.
Actual Pi streaming and tool execution through a Cloud-backed Wendy connection
also passed; see [client setup](client/README.md). CI machine identity remains
unfinished.

## What is packaged

- NVIDIA's prebuilt [PAIR 1.0.0 Linux ARM64 services](https://github.com/NVIDIA/Personal-AI-Router/releases/tag/v1.0.0),
  verified against the release archive SHA-256. Component versions differ from
  the release version: its broker is 1.3.1 and proxy is 1.4.0.
- A small Python supervisor for the official broker's documented stdio
  JSON-RPC interface. It exposes management through a private Unix socket;
  inference still goes directly through NVIDIA's proxy.
- An optional, separate ARM64 Ollama service pinned by image digest. Only this
  service has GPU access. PAIR adopts it over loopback; no automatic model or
  engine installation occurs.

The pilot verified PAIR adoption of the full Ollama server, GPU inference, and
a structured tool call with its follow-up through the gateway API. This does
not establish broad coding quality. The subsequent Pi fixture verified a real
read/edit tool round trip through the authenticated client connection. The bundled
PAIR llama.cpp runtime instead targets CUDA 13.4; driver and GPU compatibility
must be checked before choosing it. The wrapper accepts `PAIR_ENGINE=llamacpp` for
separate experiments, but this manifest uses Ollama.

PAIR state is persisted in `pair-state`; models use `pair-models`. Each device
must have its own state and key pair. Never copy an initialized state volume to
another device. Wendy persistence is `noexec`, so runtime executables live in the
image. Do not use PAIR's managed engine installer against this persisted state.

## Local validation

```sh
wendy --json project validate scripts/pair
docker build --platform linux/arm64 -t wendy-pair:local scripts/pair
```

The download stage rejects other architectures. All PAIR binaries remain
unmodified. `fetch.py` verifies the archive, upstream license and notices before staging
them. The Python base and Ollama image are pinned by digest.

To exercise real PAIR services on a spare Mac ARM64 or Linux ARM64 machine,
download and verify the corresponding official release bundle, extract it, then:

```sh
python3 scripts/pair/smoke.py --bundle /absolute/path/to/bundle --log /tmp/pair-smoke.log
```

This test starts actual PAIR listeners and LAN advertisements with temporary
state. It refuses occupied PAIR ports, downloads no models and stops only its own
processes. It verifies control/proxy startup without a local engine, explicit
no-model reporting, RPC errors, node/cluster identity across restart, graceful
stop, broker-crash failure/cleanup and refusal of an occupied API port.
It also freezes the real broker and verifies shutdown during a blocked health
request finishes within nine seconds.
It does not simulate or claim two-node routing.

The Mac ARM64 bundle passed these checks on November 17, 2026. The Linux ARM64
image was subsequently built with an existing Wendy BuildKit host and run on
an Orin Nano gateway and a Thor worker. The gateway routed streaming inference,
a structured tool call and its follow-up, and competing requests to the Thor
using the retained Coder-30B GGUF imported into Ollama. The generated function
passed five bounded checks including unhashable lists and dictionaries. Closing
a client stream allowed a subsequent request; server-side cancellation timing
was not measured. These are API checks through gateway loopback, not Pi or
Wendy Net client acceptance. Stopping the worker released its GPU allocation;
the gateway returned HTTP 502 after 15 seconds, and inference recovered after
restart with pairing retained. Pilot apps were then stopped on both devices.
A second worker and distribution remain untested.

## Deployment after devices are selected and free

Use one gateway and the available Thor on the same trusted LAN. Check Dev enrollment,
device ownership, existing apps, free disk/RAM, driver version, GPU use and
port conflicts first. PAIR uses host networking for mDNS and peer connectivity.
The manifest omits group isolation: `isolation: "isolated"` forces CNI bridge
setup for multi-service apps even when a service requests host networking.
Its peer control/telemetry listeners must remain on the trusted network;
telemetry is not authenticated. Do not expose these ports to the Internet.

From this directory, a gateway deployment with an available image builder is:

```sh
wendy --json run --device GATEWAY --service pair --detach --skip-cloud-registration --yes
```

On the Thor, select only its worker services (the bridge is gateway-only):

```sh
wendy --json run --device THOR --service model --detach --skip-cloud-registration --yes
wendy --json run --device THOR --service pair --detach --skip-cloud-registration --yes
```

The pilot used `--build-host=THOR --max-concurrency 1` for both builds. Same-device
Thor delivery worked. Gateway delivery worked initially, but subsequent remote
transfers failed with `no authenticated local wendy net route` while Net was
disabled. The gateway could reuse its already delivered image through Wendy's
image-only Compose support and the same `wendy.json` runtime settings. This is
not a reliable fresh-device deployment path until builder-to-device delivery is
verified. Do not enable Net or install a builder implicitly.

The API proxy has a fixed port, **11435**. Ollama binds only to
`127.0.0.1:11434`. Existing owners of either port must be resolved before use;
the wrapper refuses a conflicting API port rather than silently moving it.
PAIR's `force_ports` setting is explicitly false so it cannot relocate the
separately managed backend. No existing settings are silently overwritten.

The `pair` health check proves control services and the local proxy respond;
`model_inventory_available` and `visible_models` describe inventory only.
An empty, unpaired gateway can be healthy without serving any inference.
Docker health status alone is not a model-quality or GPU check. The supervisor
exits after repeated control/proxy failures so Wendy can restart it.

## Pairing and management

Run the following **inside each running `pair` container**, through authorized
Wendy device access. Resolve the exact container ID from the app list; do not
select by a loose prefix. The private socket is `/run/pair/control.sock`.

```sh
python3 /opt/pair/pair.py health
printf '{}' | python3 /opt/pair/pair.py rpc discovery:get-nodes
printf '{}' | python3 /opt/pair/pair.py rpc nodes:get-initial
```

On the gateway, invite one worker by its LAN address:

```sh
printf '{"address":"WORKER_LAN_IP","port":14321}' |
  python3 /opt/pair/pair.py rpc cluster:invite-node
```

Record the returned invitation ID and PIN privately. On that worker, inspect
`nodes:get-initial` for the pending invitation, then provide that invitation ID
and PIN on stdin to `rpc cluster:respond-to-invite`:

```json
{"inviteId":"INVITATION_ID","accept":true,"pin":"PIN"}
```

Confirm `cluster:invite-status` on the inviter returns `state:"paired"`, then
repeat when another worker is added. Pending is not paired. The helper exits nonzero
for upstream errors and terminal failed/rejected/expired pairing results.
Do not run `nvpair-tui` alongside the service: it starts a second broker.
See NVIDIA's [pairing protocol](https://github.com/NVIDIA/Personal-AI-Router/blob/v1.0.0/services/nvpair-cluster-manager/README.md).

## Model import and acceptance

Reuse the retained Qwen3-Coder-30B-A3B-Instruct Q4_K_M GGUF after verifying its
SHA-256, instead of downloading another large model. Preserve its source. Stage
it deliberately in the worker's model volume and import with an Ollama Modelfile
using `FROM /models/import/MODEL.gguf`. Allow disk space for both the staged file
and imported model (about 37 GB together). No import runs automatically.

Use the same model name when adding another worker. Inspect Ollama `/api/show` for the
resulting chat template and tool capabilities, then verify a real tool call;
successful GGUF import alone is insufficient. Confirm GPU offload from model
logs and device measurements, not merely a successful API response.

Before calling the cluster usable, record:

1. Real model listing and streaming completion through gateway loopback
   `http://127.0.0.1:11435/v1`, with evidence identifying the serving worker.
2. Competing requests on the one worker; stop it and verify the gateway fails
   clearly, then recovers after restart. Never silently replay a partly streamed
   generation. Distribution and failover to another worker require a second
   worker and remain untested until one is available.
3. A Pi coding task, tool call, cancellation, cold/warm latency and memory use.
4. App-start timings with and without loaded models, and owner reclaim by
   stopping **both** services on a Thor. PAIR does not own adopted Ollama's
   lifecycle; stopping only PAIR does not release the model's GPU memory.
5. Restart/pairing persistence, invalid access rejection and logs for failures.

Use Wendy's app stop command for `sh.wendy.pair`, verify both `pair` and `model`
are stopped and GPU memory is released. Retain volumes for rollback/restart;
remove only this app if abandoning the pilot. No Agent, OS, enrollment or power
changes are part of this app.

## Wendy Net and later networks

[The client adapter](client/README.md) connects the host-network API to an
isolated app-port claim through a private Unix socket. An explicit Cloud asset
selector makes `wendy net forward` carry the stream inside the authenticated
operator-to-Agent mTLS connection through Wendy Cloud. Real Pi acceptance passed
with P2P participation and all carriers disabled. This is one forwarded port,
not Wendy Agent for Mac's full Mesh VPN interface; that client still lacks
Cloud v2 UUID support. No public HTTP endpoint was added. CI service-identity
admission remains unfinished; borrowed human credentials are not a CI solution.

Keep PAIR peers on one LAN for this version. Cross-network discovery and peer
communication through Wendy Net are a later extension.
