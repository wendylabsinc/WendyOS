# Container task-start probe

This pinned ARM64 BusyBox image serves one static JSON response at device
loopback `http://127.0.0.1:18091/health`. Every process start creates a new
instance UUID. It has no model, GPU entitlement, persistence, LAN listener,
Cloud registration or forwarding.

Only run after explicit clearance for the exact Dev Thor in the parent README.
Prepare it once from this directory using the already enabled same-device
builder (never auto-enable the role):

```sh
export PILOT_DEVICE=cloud://api.dev.wendy.sh:443/tenant/45daaa8d-c04a-44b7-929e-b70aa6c124b9/asset/5f834335-6318-4dbd-963a-2dcadae07591
wendy --json --device "$PILOT_DEVICE" run --build-host="$PILOT_DEVICE" --deploy --no-restart --skip-cloud-registration --build-type docker
wendy --json --device "$PILOT_DEVICE" device apps start sh.wendy.inference.probe --detach
wendy --json --device "$PILOT_DEVICE" device apps stop sh.wendy.inference.probe
```

The measurement is five **starts of the existing deployed container task** per
phase: model unloaded, loaded and idle, unloaded again. Build/image transfer
and initial container creation happen before the baseline. Do not flush caches,
reboot, alter power or disturb unrelated apps between phases. Record the first
start separately from the later restarts; all use the same image/config.

For each trial, stop the probe and require connection-refused evidence. Start a
read-only observer through authenticated `device shell` before issuing the
start request. Poll the loopback health URL, retain the new instance UUID and
timestamps, and sample `/proc/meminfo`, CPU counters and disk counters. Retain
all CLI failures, timeouts and late readiness. A client request-to-observed-ready
number includes CLI/Cloud admission and the observer's return transport latency.
The JSON marker's PID1 ticks and uptime describe process-to-marker timing only.

Read `wendyos-agent.service` journal events named `Container start phase timings`
for this `container_name`. Correlate each event with the trial's request/ready
window; retain `total`, `new_task` and `runtime_start`. Those server measurements
separate runtime work from client transport. Capture unavailable PSI explicitly;
CPU iowait, disk I/O counters and sampled available RAM are limited proxies,
not proof of no pressure or an absolute peak.

The 2026-11-10 pilot's exact stdlib observer, driver, raw CLI/journal records and
summary are retained outside Git in the Inference space's
`evidence/thor-pilot-20261110T175958Z/`. The driver is operational evidence, not
a general deployment or benchmark service. After the final phase, stop both
Inference apps and remove only the probe; retain the installed model app and
model cache for an authorized later run.
