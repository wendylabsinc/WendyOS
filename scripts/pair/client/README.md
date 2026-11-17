# Pi through Wendy Net

This adds client access to the local-network PAIR gateway. It keeps NVIDIA's
PAIR binaries, peer pairing and loopback-only client API unchanged.

```text
Pi → localhost:18080 → wendy net forward with a Cloud selector
                      → Wendy Cloud relay carrying operator↔Agent mTLS
                      → Nano running mesh app, port 18080
                      → nginx → private Unix socket → nginx
                      → Nano PAIR loopback API → paired Thor → Ollama
```

The host-network bridge and isolated ingress use the same pinned ARM64 nginx
image. Only `pair-client` is shared between them; neither the model volume nor
PAIR's identity/control socket is exposed. Unix directory/socket access is
restricted to root and nginx's group. The bridge has no TCP listener. The ingress
publishes one Wendy Net port without mDNS advertisement or an Internet/LAN API.
Only `GET /v1/models` and `POST /v1/chat/completions` are proxied; other paths and
methods fail. `/healthz` checks ingress liveness, not model availability.

Wendy's existing same-tenant operator/device admission authorizes the stream.
It requires the selected device's authenticated Agent connection and a live
mesh-app port claim. This introduces no new PKI or Cloud identity. The local Pi
key below is a dummy configuration value, not an authentication mechanism.
Unattended CI machine identity remains separate work.

## Deploy and connect

This is a Cloud-backed single-port connection, not the Wendy Agent for Mac's full Mesh VPN
interface. `wendy net forward` reuses the selected Cloud Agent connection with
endpoint mTLS inside the relay. The broker cannot read the HTTP payload. The
historical `mesh` app-network name supplies isolated app-port admission; no P2P
participation, Ethernet peering, Bluetooth, NAN, roaming or sharing is required.
Keep those settings unchanged. Check device identity and port 18080 ownership.

The following are the intended build/deploy commands from `scripts/pair`.
On the tested Agent versions, Thor-to-Nano image delivery failed with
`no authenticated local wendy net route`; these are not a verified fresh-device
installation. The successful cached-image procedure is described below.

```sh
wendy --json run --device NANO --service bridge --build-host=THOR --max-concurrency 1 --detach --skip-cloud-registration --yes
wendy --json run --device NANO --prefix client --build-host=THOR --detach --skip-cloud-registration --yes
```

On the Thor, select only the worker services; the bridge is gateway-only:

```sh
wendy --json run --device THOR --service model --build-host=THOR --detach --skip-cloud-registration --yes
wendy --json run --device THOR --service pair --build-host=THOR --detach --skip-cloud-registration --yes
```

Existing verified worker installations can instead be started with
`wendy --json device apps start sh.wendy.pair --device THOR --detach`.
The retained model must already be imported and the nodes paired as described
in the parent README. A successful deployment is not inference readiness.

On the developer machine, keep this command running:

```sh
wendy --json net forward 18080:18080 --device cloud://api.dev.wendy.sh:443/tenant/TENANT_UUID/asset/NANO_UUID
```

In another terminal, prepare an isolated Pi configuration and launch it:

```sh
mkdir -p "$PWD/.pair-pi"
cp pi-models.json "$PWD/.pair-pi/models.json"
PI_CODING_AGENT_DIR="$PWD/.pair-pi" pi --provider wendy-pair --model inference-coder30b:latest --thinking off
```

Run that configuration setup from this directory, then keep its absolute path
when starting Pi from the project being edited. Do not replace existing global
Pi settings. The model has an 8192-token context budget. Start with small tasks.

`pi_accept.py --output /absolute/new/evidence-directory` runs installed Pi with
an isolated configuration and temporary coding fixture. It requires the forward
to be running, enables only the read/edit tools, and checks actual
stream events, a successful edit tool call and the resulting Python behavior.
The fixture is not filesystem-sandboxed: those tools can access paths outside
its working directory. The recorded run touched only `calculator.py`. No paid
model or global Pi configuration is used.

## Failure and stop behavior

Both nginx layers disable proxy buffering and retries. Client disconnects close
upstream requests; the acceptance check must distinguish that transport behavior
from the model server's actual cancellation timing. A missing Unix bridge or
stopped PAIR returns an HTTP upstream failure. A stopped ingress revokes Wendy
Net admission. Closing `net forward` closes its local listener and owned flows.

Stop client ingress first, then the gateway and worker groups:

```sh
wendy --json device apps stop sh.wendy.pair-client --device NANO
wendy --json device apps stop sh.wendy.pair --device NANO
wendy --json device apps stop sh.wendy.pair --device THOR
```

Stopping both worker services releases its GPU allocation. Volumes remain for
restart. No P2P settings need changing. Do not disconnect another operator's
VPN session or alter unrelated apps.

## Verified on November 17, 2026

Pi 1.5.2 completed the fixture through an explicit Dev Cloud asset selector in
15.69 seconds: 145 text deltas, successful read/edit calls, and four arithmetic
checks. No LAN fallback was used for the client connection. This is a bounded
coding-agent wiring check, not a general assessment of model quality.

Unexpected routes returned 404 and wrong methods 403; direct LAN port 18080
was refused and the direct PAIR API returned 403. Stopping ingress revoked new
forward admission; restarting restored it. Closing a client stream was followed
by a successful READY request in 0.60 seconds. Server cancellation latency was
not measured. Gateway, ingress and worker were left running; P2P participation
and all carriers were false on both devices. CI service identity and the full
Mac Mesh VPN's Cloud UUID support remain separate gaps.

## Cached-image deployment used on these devices

The gateway already had `localhost:5000/sh.wendy.pair-pair:latest`. The new nginx
image was built by the Thor's existing BuildKit, exported as OCI, transferred
through authenticated Wendy device shells, SHA-256 checked at both ends, and
imported into the Nano image cache with `nerdctl load`. This only imported an
image; Wendy created and owns every running container. No registry was exposed.

OCI tar SHA-256: `edd706f439577597303b30ce7022d6e7d91bf9520a174af7c34194b68e6dc840`.
The image reference is `localhost:5000/sh.wendy.pair-client:latest`.
To repeat deployment from those existing caches, create two temporary projects:

1. Gateway: copy the parent `wendy.json`, retain only `pair` and `bridge`, and
   remove their build `context` fields. Add `compose.yaml` with `pair` using
   the PAIR image above and `bridge` using the client image, with
   `depends_on: [pair]` and `restart: unless-stopped` on both services.
2. Ingress: copy this directory's `wendy.json`; add `compose.yaml` with service
   `api`, image `localhost:5000/sh.wendy.pair-client:latest`, and
   `restart: unless-stopped`.
3. Run each project with
   `wendy --json run --device NANO --prefix /absolute/project --detach --skip-cloud-registration --yes`.

The local evidence retains the exact Compose projects, OCI transfer script and
checksums. Fresh-device build/delivery still needs a supported builder route;
this cache procedure does not establish one. Existing installations need only
`device apps start`, not another deployment.
