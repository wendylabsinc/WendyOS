# Inference: one Orin Nano pilot

A single `sh.wendy.inference` Wendy app serves Qwen3-4B Q4_K_M through
llama.cpp. One slot, 4096 tokens of context, 512 default output tokens, four
CPU threads and a 5 GiB cgroup ceiling keep the experiment modest. Jetson GPU
allocations can escape ordinary cgroup accounting; the limit is not proof of
whole-device memory safety. Measure device RAM and GPU activity together.

**Local preparation only.** No completed image build, model download, Nano inference,
quality result, throughput, memory measurement or reclaim check has been
performed for this example. Device ownership clearance remains unresolved.
Historical enrollment/auth/agent restrictions do not establish a blanket
reservation, but current idleness alone does not clear the deployment gate.
Do not deploy until that gate is explicitly cleared. Only the Dev device
`kb-jetson-orin-nano-03-dev` is in scope. No other devices, VPS, Cloud changes,
forwarding configuration, OS/Agent updates, enrollment changes or power changes.

## Pins and architecture

`pins.json` is handwritten upstream metadata, checked on 2026-11-09:

- [llama.cpp v0.9.0](https://github.com/ggml-org/llama.cpp/releases/tag/v0.9.0),
  commit `cd959bae99ff4bed22bef2604f45241c09bbb8c8`.
- [Official Qwen3-4B GGUF metadata](https://huggingface.co/api/models/Qwen/Qwen3-4B-GGUF/revision/bc640142c66e1fdd12af0bd68f40445458f3869b?blobs=true):
  revision, 2,497,280,256 bytes and LFS SHA-256 pinned. No Hugging Face key is
  needed. First start downloads to the `inference-models` persist volume;
  every start verifies size and digest. A mismatch aborts. Redeploys retain it.
- [NVIDIA CUDA images](https://hub.docker.com/r/nvidia/cuda/tags?name=12.6.3):
  Dockerfile pins the ARM64 child manifests of the official CUDA 12.6.3 devel
  and runtime images. Both registry manifest platforms were checked as
  `linux/arm64`. Build source explicitly with `CMAKE_CUDA_ARCHITECTURES=87-real`
  and inspect the emitted library with `cuobjdump`; a missing SM87 fails build.
  This bundles CUDA 12 libraries rather than using a Thor-only binary.
  [NVIDIA documents driver backward compatibility](https://docs.nvidia.com/deploy/cuda-compatibility/why-cuda-compatibility.html).
  **That is a compatibility rationale, not evidence of this image running on
  WendyOS JetPack 7.2/CUDA 13.2.** Driver injection, library loading, actual GPU
  offload and sustained behaviour must be verified on the cleared Nano.
- [Pi 0.73.1](https://github.com/earendil-works/pi/releases/tag/v0.73.1): official
  Darwin/Linux ARM64 archive hashes are recorded. The harness rejects a different
  version. The npm alternative is `@mariozechner/pi-coding-agent@0.73.1`.
  Local preparation used Node `v26.12.1`, Python `3.15.2` and Wendy CLI
  `2026.10.26-150335`; record actual versions with each live run.

The network entitlement permits the public model download and serving on the
host network. The GPU entitlement provides CDI devices/libraries; persistence
holds only the pinned weights. There is no `admin` or `http` entitlement, no
public forwarding registration, UI, scheduler or gateway. A failed startup
exits nonzero. Deployment uses `--no-restart` so failure does not loop.

## Prepare locally

From this directory, install a private pinned Pi client outside the checkout:

```sh
npm install --prefix /tmp/inference-pi --no-audit --no-fund @mariozechner/pi-coding-agent@0.73.1
export PILOT_TEST_PI=/tmp/inference-pi/node_modules/.bin/pi
python3 -m unittest -v test_validation.py
```

The local tests run **real Pi against a synthetic HTTP peer**, checking Pi's
streaming parser, split tool arguments, execution, and the actual tool result
replayed in a second model request. Other cases reject malformed/truncated SSE,
error frames and a corrupt model cache. This is client/parser evidence only.
It does not test model quality, CUDA or the Wendy deployment path. Without
`PILOT_TEST_PI` the Pi case is visibly skipped; that is not a full pass.

ARM64 image build using the existing Apple Container builder (no remote
device builder):

```sh
container build --platform linux/arm64 --progress plain -t wendy-inference:pilot .
```

Apple Container `1.6.1` is installed and its existing ARM64 builder is running
with 2 CPUs and 2048 MiB RAM. Docker is not required: Wendy supports
`--builder apple-container`. A local attempt on 2026-11-09 was cancelled at
its fixed 600-second limit (wrapper exit 124, CLI: `interrupted: "exiting on
signal 2"`). CMake confirmed `aarch64`, CUDA 12.6.85 and `87-real`; the last
reported step was CUDA object 140 of 384. No compiler error or OOM appeared
in the captured output. This is an **incomplete build**, not an established
resource or compatibility failure. Final linking, `cuobjdump` verification
and image export remain pending. No repeat build was started that day.
No builder installation, restart, resize or configuration change was made.
Python tests alone do not establish image build success.

## Deploy only after ownership clearance

Recheck the target identity, Dev tenant, current apps, recent logs, current LAN
address and idle state. CLI examples below were checked against local help;
none have been executed against the Nano by this example.

```sh
export PILOT_DEVICE=cloud://api.dev.wendy.sh:443/tenant/45daaa8d-c04a-44b7-929e-b70aa6c124b9/asset/ba63b83c-09f3-4df3-8697-7ded683c7cbb
wendy --device "$PILOT_DEVICE" --json device info --read-only
wendy --device "$PILOT_DEVICE" --json device apps list
wendy --device "$PILOT_DEVICE" --json device top --read-only
```

The dedicated, disposable pilot key must contain only ASCII letters/digits,
at least 32 characters. Never reuse Wendy, Cloud, admin or model-provider
credentials. The app writes its key to a mode-0600 file in the container's
transient filesystem; it is not baked into the image or persisted with weights.
Wendy keeps the configured environment in the container definition, so treat
this key as available to device operators. Use only synthetic prompts/results.

For a concrete direct-LAN client path, first verify that **this Nano** still
owns `192.168.50.251`. If it does not, stop and update the explicit address
allowlists in `serve.py` and `validate.py` after confirming the replacement.
The endpoint uses HTTP on this private LAN, not encrypted transport; the key
and synthetic traffic can be observed there. Only use the trusted pilot LAN.
There is no SSH requirement and no tunnel or Cloud forwarding change.

```sh
export INFERENCE_API_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
wendy --device "$PILOT_DEVICE" --json run --prefix . --build-type docker --builder apple-container --detach --no-restart --skip-cloud-registration --env "INFERENCE_API_KEY=$INFERENCE_API_KEY" --env INFERENCE_HOST=192.168.50.251
```

This binds only the confirmed Nano LAN address, port 18090. Without
`INFERENCE_HOST`, the app defaults to loopback. Do not set a saved default
device, build on a different device, add an HTTP entitlement, or change routing.
First startup can take minutes for download/hash verification. `--detach`
returning does not prove model readiness. Follow the app logs until llama.cpp
reports model load, **all layers offloaded to CUDA**, SM87/Orin and server
readiness. A CPU fallback, loader failure, OOM or wrong GPU is a failed pilot:
stop the app, preserve the logs, and investigate locally.

```sh
wendy --device "$PILOT_DEVICE" --json device logs sh.wendy.inference --read-only --tail 200 --no-follow
```

## Real validation and evidence

Keep evidence outside the repository. Create a fresh directory for every run.
Run Pi on the operator's LAN workstation; its isolated temporary profile has
no existing auth, extensions, context files or built-in tools. Its one supplied
tool returns synthetic stock plus a random receipt unknown to the model until
the tool runs. Automatic compaction and retries are disabled for this short
4096-token experiment; overflow/errors must fail instead of hiding recovery.

```sh
export PILOT_URL=http://192.168.50.251:18090
python3 validate.py api --url "$PILOT_URL" --output /tmp/inference-api-1
python3 validate.py pi --url "$PILOT_URL" --pi "$PILOT_TEST_PI" --output /tmp/inference-pi-1
```

`api` requires healthy service, exactly one slot, rejection of a bad key and a
malformed request; then exact JSON extraction, incident summary fields and a
small prioritization/sum task. It records literal SSE, text, finish reason,
time to first text and total duration. All task outputs must match the stated
expectations with no fences or extra text. These are narrow useful-task checks,
not a broad model benchmark. Run at least three fresh repetitions and report
every failure and observed latency; do not turn misses into passing results.

It then cancels a real long HTTP stream, requires slot release within 10s and
checks a fresh completion. Under contention, a second request must remain
queued behind the occupied single slot, then finish after the first is
cancelled; failure or malformed output fails the run. This tests **HTTP
cancellation**, not Pi's interactive Ctrl-C handling. Pi cancellation remains
a separate manual live check: interrupt an active Pi turn and confirm `/slots`
returns idle within 10s and the next Pi turn succeeds.

`pi` requires real streamed text, one actual tool execution, correct tool
arguments/result, and a subsequent successful model completion containing the
random receipt and stock count. A narrated call, partial tool-only response,
error/aborted/truncated completion or wrong final JSON fails. `pi.jsonl` and
`pi.stderr` retain the client evidence. No live Pi run has happened yet.

Capture RAM/GPU/temperature **before deploy, loaded idle, during each suite,
under contention, and after stop** in a separate terminal:

```sh
wendy --device "$PILOT_DEVICE" --json device top --read-only > /tmp/inference-top-before.json
# Repeat the same command with unique loaded/active/contended/stopped filenames.
```

Snapshots can miss peaks. Sample repeatedly during requests as well as at the
named points; retain timestamps and raw readings, not just the best value.
Report device used/available RAM and app memory separately, GPU utilization,
latency, OOM/crashes and thermal drift. Stop on OOM/crash or if available RAM
falls below 1 GiB. Require no OOM/restarts, visible GPU work and at least 1 GiB
available throughout the sampled run. Memory, sustained reliability and all
performance numbers are pending real hardware checks.

## Owner reclaim / rollback

The owner can stop only this app. Do this once while idle and once during an
active streamed request; the active client must fail/cancel, not report a
successful completed answer. Verify the same device is still reachable via
`device info`, its app is stopped, GPU activity ceases and memory falls toward
the recorded baseline. A cached model file/page cache may remain on disk/in
reclaimable RAM. Stopping removes serving/GPU allocation; it does not erase
weights.

```sh
wendy --device "$PILOT_DEVICE" --json device apps stop sh.wendy.inference
wendy --device "$PILOT_DEVICE" --json device apps list
wendy --device "$PILOT_DEVICE" --json device info --read-only
python3 validate.py stopped --url "$PILOT_URL" --output /tmp/inference-stopped-1
wendy --device "$PILOT_DEVICE" --json device top --read-only > /tmp/inference-top-stopped.json
```

`stopped` requires connection refusal; resets, timeouts and HTTP responses fail. It
cannot distinguish app stop from device/network failure. The reachable-device
and stopped-app checks above are required evidence. Do not label reclaim passed
without them and the memory/GPU comparison. To remove the pilot container/image
while keeping its cached weights:

```sh
wendy --device "$PILOT_DEVICE" --json device apps remove sh.wendy.inference --cleanup --force
```

Full teardown, when intentionally discarding the pilot weights, adds
`--delete-volumes`. Do not delete unrelated apps/volumes or change the Agent.
There was no previous deployment of this app to restore. Live deploy, warm/cold
startup, GPU verification, three quality/Pi repetitions, HTTP and Pi cancel,
contention, sampled memory/thermal behaviour, stop during generation, and
reclaim/rollback are all **pending** until device clearance and real execution.
