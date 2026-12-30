# Driver add-ons give apps their devices through CDI — design

Status: approved (2026-12-18)
Repos: WendyOS-Builder (packer, apply script, test fixture), WendyOS (agent, `wendy.json`, docs)

## Why

A customer can build and install a driver add-on today (for example the Hailo-8
PCIe driver on a Pi 5), but no Wendy app can use the device: no entitlement grants
`/dev/hailo0`. We do not want to add agent code for every driver, and we
cannot build and maintain every driver ourselves. So a driver add-on must be able to
declare its own devices, and an app must be able to ask for them, with no
driver-specific code in the agent.

An official devkit download with a build guide, and org code-signing for drivers, are
separate designs.

## Goals

- A driver add-on declares its devices as a CDI spec in `driver.json`.
- An app requests a device by its CDI name in `wendy.json`.
- The device is only offered while the add-on is active (its hardware is present and
  it won the collision check).
- No driver-specific code in the agent.
- Works for customer-built add-ons and for our own.

## Non-goals

- Publishing an official Hailo add-on. Hailo-8 is the first test case only; its
  `driver.json` stays outside the repo.
- Changing how NVIDIA CDI works (`gpu` / `display` entitlements stay as they are).
- Driver signing and the devkit download.
- Add-ons shipping userspace files (libraries) for apps.

## Anti-goals (a failure even if it works)

- Any app getting a device it did not ask for by name.
- An add-on being able to run code on the host through CDI (hooks), or to mount host
  files into apps.
- Breaking existing add-ons (`intel-be202`, `wendyos-hello`) or their activation.
- A device that stays offered after its add-on is removed or its card is gone.

## Constraints

- The base image has no JSON parser, so the shell apply script must not parse JSON.
  The packer (Python, build host) validates everything; the agent (Go) validates again.
- The apply script runs `Before=wendyos-agent.service`, and again on every driver
  install or removal. The udev-started `--late` run exists only for add-ons bundled
  in the image; a /data add-on whose card enumerates after boot stays inactive until
  the next apply (see Known limitations).
- The agent ignores entitlement types it does not know and starts the app without
  that access. Only the CLI's `checkAgentEntitlements` stops such a deploy, using the
  type list the agent advertises (`advertisedEntitlementTypes`).
- The agent builds the OCI spec itself, so containerd's CRI-only CDI support does not
  apply.
- Major/minor numbers of driver char devices are dynamic. The agent already records
  every granted device in the `sh.wendy/pinned-devices` annotation and repairs the
  numbers at container start (`oci/device_resolver.go`, `pinneddevices.go`).

## Approaches

- **A — the apply script exposes the spec (chosen).** The packer puts the
  spec into the add-on's inert payload; the apply script exposes it, like modules,
  firmware and udev rules, only when the add-on is active; the agent reads exposed
  specs. One place decides whether an add-on is active.
- **B — the agent reads the specs straight from merged add-ons.** No shell change, but
  "is this add-on active" would exist twice (shell and Go) and could drift, and a
  spec for an absent card could be offered.
- Dropped: containerd's CDI support (CRI only); the upstream CDI Go library (a second
  CDI implementation next to `go/internal/agent/cdi`, without its renumbering repair).

## Decided

1. Apps request devices by CDI name (`vendor/class=device`), not by add-on name.
2. Approach A.
3. Only the app that names a device gets it; add-on specs may not contain hooks.

## The design

### `driver.json` (Builder)

A new optional `cdi` object, in CDI's own JSON shape minus `cdiVersion` (the packer
adds it):

```json
"cdi": {
  "kind": "hailo.ai/npu",
  "devices": [
    { "name": "hailo0", "containerEdits": { "deviceNodes": [ { "path": "/dev/hailo0" } ] } }
  ]
}
```

Allowed content (the policy; checked by the packer and again by the agent):

- `kind`: `vendor/class`. Both start and end with a letter or digit; in between they may
  use `_`, `.` and `-`.
- `devices[].name`: the same, plus `:`; unique within the spec; `all` is reserved.
- `containerEdits` (per device, and optionally spec-level): only `deviceNodes` and
  `env`.
  - Every device declares at least one device node of its own, so `=all` cannot succeed
    without hardware.
  - A device node has only `path`, `type` and `permissions`. `path` must be under `/dev/`
    and is both the host and the container path; `type`, if set, is `c` or `b`; the
    number is always resolved from the live node.
  - `env` entries follow the rules every other caller gets
    (`appconfig.ValidateEnvEntries`): a POSIX name, no `LD_`, `DYLD_` or `WENDY_` prefix,
    one line. A variable is a default: the image's or the app's own value stays.
- Rejected: `hooks`, `mounts`, `hostPath`, `intelRdt`, `additionalGIDs`, and any other
  field.

### Packer (`scripts/pack-sysext.sh`)

- Validates `cdi` with the policy above (`scripts/driver_cdi.py`); an invalid spec fails
  the pack.
- Writes it into the payload as
  `usr/lib/wendyos-driver-payloads/<name>/cdi/<vendor>/<class>.json`, with
  `cdiVersion` added.
- The path encodes the kind, so the apply script can derive the claim from the file
  path without parsing JSON (same trick as firmware).

### Apply script (`wendyos-sysext-apply.sh`)

The CDI spec becomes a fourth payload kind next to modules, firmware and udev:

- `make_claims`: one claim `cdi:<vendor>/<class>` per spec file.
- `payload_collision` already handles it: a second active add-on with the same kind is
  skipped as a whole, like any other collision.
- `expose_payload`: link the spec to `/usr/lib/wendyos-cdi/<vendor>/<class>.json`.
- `prior_claim`: map `/usr/lib/wendyos-cdi/*` back to its `cdi:` claim.
- Snapshot, rollback, `hide_payload`, removal and the `--late` run then work as for the
  other kinds, except that a failed add-on's spec is not exposed again when its rollback
  is incomplete. A removed or inactive add-on leaves no exposed spec.

### `wendy.json` (WendyOS)

A new entitlement type `device` with a required `cdi` list:

```json
{ "type": "device", "cdi": ["hailo.ai/npu=hailo0"] }
```

- Each entry is a fully qualified CDI name, `vendor/class=device`.
- A named device is strict: it must be declared and its nodes present.
- `vendor/class=all` means every declared device whose nodes are present on this
  host; it fails if none is. So an add-on can declare `hailo0`..`hailo3`, and
  `=all` works on a board with one card.
- Validation: list not empty, each name matches the grammar.
- Added to `ValidEntitlementTypes`, `validateEntitlements`, `wendy.schema.json` (and
  the parity test), `wendy project`, and `docs/device/entitlements.mdx`.

### Agent (WendyOS)

At container create, after the entitlements and before device entries are de-duplicated
(`containerd/addon_cdi.go`, `cdi/addon.go`, `cdi/addon_apply.go`):

1. The app's and its service's CDI names are sorted and de-duplicated.
2. For each name, `cdi.GrantAddonDevices` reads
   `/usr/lib/wendyos-cdi/<vendor>/<class>.json` and validates it against the same policy
   as the packer.
3. Each node gets a device entry, a pin (`sh.wendy/pinned-devices`) and a cgroup rule for
   its own major:minor with the declared permissions. A path another grant already pinned
   is shared if it is the same device, and refused if it is not.
4. What was added is recorded in `sh.wendy/cdi-addon-edits`, one record per container.
   The NVIDIA path and its `sh.wendy/cdi-edits` record are not touched.
5. If a requested kind or device is missing or its spec fails the policy, the deploy is
   refused and the app's previous version keeps running. At a later start, the start fails
   with the existing exit reason `device_unavailable` ("hardware the app asked for is not
   present"). The message names the device and the reason: "CDI device
   hailo.ai/npu=hailo0 is not available: no active driver add-on provides hailo.ai/npu;
   is the driver add-on installed and its hardware present?" The CLI hint for
   `device_unavailable` also points at `wendy device drivers list`, since
   `wendy device hardware list` does not show CDI devices.

The grant comes after the entitlements because the camera entitlement skips a whole-major
rule when a rule for that major already exists.

**Capability.** The agent advertises `device` in `advertisedEntitlementTypes` only
when the image can expose specs: the new image ships the `/usr/lib/wendyos-cdi`
directory as its marker, and it is never present on plain-Linux agents. The existing
CLI check then refuses a deploy to an agent or image that cannot serve it. If an app
with `device` still reaches an agent on an old image (for example through a cloud
release), the deploy is refused and the message says the OS image does not support
driver devices and must be updated, not "is the add-on installed".

**At every container start,** `refreshAddonCDIForStart` takes the recorded grant back,
repairs the device numbers of what is left, and grants the requested names again from the
current specs. The stored spec is written only when the record changed or a number was
repaired. Devices the add-on no longer declares are dropped, moved or added nodes and env
are updated, and missing ones refuse the start as above. The existing start-time
device-number repair (`refreshAcceleratorAccessForStart`) does not run for `device`: its
pin check would refuse a `serial` app whose USB adapter re-enumerated.

**While an app runs,** removing the add-on or losing the card does not stop it: the
module stays loaded until reboot (driver removal already says a reboot may be
needed), and the next start re-checks.

### Compatibility

- Old agent (any image): does not advertise `device`, so the CLI refuses the deploy. An
  agent too old to advertise its entitlement types, or a cloud release, still runs the
  app there without its devices, and the agent does not store their names. After an agent
  update its start is refused until it is deployed again.
- New agent on an old image: no marker, so `device` is not advertised; the CLI refuses
  the deploy, and the agent refuses anything that bypasses the CLI with the "update the
  OS image" message.
- Add-ons without `cdi` are unchanged. An old apply script ignores the new `cdi/`
  payload directory (it stays inert): the driver works, the device is not offered.

### Known limitations (v1)

- Cloud release deploys (`release_start.go` / postbox) skip the CLI's entitlement
  check. This already applies to every entitlement type; the agent-side "update the
  OS image" failure covers `device`.
- A /data add-on whose card enumerates after boot is not activated until the next
  apply (reboot or driver install). Fine for PCIe cards like Hailo-8, which enumerate
  before the apply runs. Add-ons can only match PCI devices today anyway.
- `wendy device drivers list` does not show CDI names (needs a proto change).

### Testing

- Builder `scripts/driver_cdi_test.py`: each rejected field; bad kind and name grammar.
- Builder `scripts/pack_sysext_test.py`: valid spec packed at the right path; an invalid
  one fails the pack.
- Builder `scripts/driver_activation_test.py`: spec exposed only when the PCI match
  passes; hidden on rollback; same-kind collision skips the second add-on;
  the `--late` run exposes it for a bundled add-on; the snapshot path allowlist covers
  `/usr/lib/wendyos-cdi`.
- Test fixture: `drivers/wendyos-hello` registers a misc char device
  (`/dev/wendyos_hello`) and declares `cdi` kind `wendy.sh/test`. This lets CI and any
  test board exercise the full path without Hailo hardware.
- WendyOS unit tests: appconfig validation and schema parity; policy checker; create
  with a fake spec directory (device granted, cgroup rule, pinned device); `=all`
  with some and with no devices present; missing spec gives `device_unavailable` with
  the device named; no marker gives the "update the OS image" message;
  `advertisedEntitlementTypes` with and without the marker; start-time rebuild after
  the spec or the device numbers change; an unchanged grant writes nothing; a device
  another entitlement granted survives the add-on's.
- Hardware: Pi 5 with the hello fixture (any Pi 5); Pi 5 + Hailo-8 with the
  out-of-tree `hailo-pcie` add-on and an app running `hailortcli fw-control identify`
  (needs a Hailo-8).

## Design calls (approved 2026-12-18)

- Spec inline in `driver.json` as JSON, not a separate YAML file: the packer has no
  YAML parser, and it keeps one manifest per driver.
- Exposed under `/usr/lib/wendyos-cdi/<vendor>/<class>.json`, not `/run/...`: it reuses
  the apply script's existing expose, rollback and claim machinery, which works on the
  writable `/usr` layer.
- No `mounts` in v1: add-ons cannot ship userspace files yet, so there is nothing safe
  to mount. Revisit with that feature.
- Missing device = the deploy or the start is refused, rather than starting without it:
  an app that asked for a device and silently lacks it fails later with a worse error.
