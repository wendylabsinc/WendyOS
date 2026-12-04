# Small Apps & Deployments HTTP fixture

This is a separate, genuinely small workload for functional tests while the
large Python fixture remains the active-upload timeout regression. Neither the
original Python source/layouts nor its run evidence is replaced.

The static Linux ARM64 Go executable runs in `scratch`. Its baked version is
linked into the binary and cannot be changed by deployment environment. The
HTTP response has the same `app`, `attempt`, `version`, `unit` and `fileOnly`
fields as the Python workload. `E2E_HTTP_PORT` sets the listener for every version.
Version `3.0.0` intentionally exits before serving. A nonempty
`E2E_FAIL_ON_BOOT_ID` matching the read-only Linux boot ID intentionally fails
only that host; another ID leaves the same image running.

From the repository root, using the installed Go toolchain and local Docker
Engine/Buildx:

```sh
WENDY_E2E_APPS_DOCKER_HOST="$(docker context inspect --format '{{.Endpoints.docker.Host}}')" \
WENDY_E2E_APPS_DOCKER_PLUGIN_DIR=/absolute/docker-cli-plugins \
WENDY_E2E_APPS_SMALL_CONTROL_PORT=49363 \
WENDY_E2E_APPS_PREPARE_SMALL_OUTPUT=/absolute/new/fixture-directory \
  bash swift/Scripts/E2ETest.sh --no-managed-agent --no-parallel \
    --filter AppsSmallLayoutPreparation
```

Run on a local macOS CLI with system bsdtar/curl, a local Unix Docker socket,
and the directory containing the installed `docker-buildx` plugin. Exclusively
reserve the engine/builder and selected loopback port before running. The output
directory must not exist; its parent must exist. Swift cross-compiles with CGO off,
strips symbols, and builds `A` (`1.0.0`), `B` (`2.0.0`) and `fail` (`3.0.0`)
layouts. The same build exports OCI and loads the local engine without a push,
base image pull or network build step. Go dependencies are standard library only.
Buildx may bootstrap its ordinary BuildKit tool image in the local engine.

It verifies ELF ARM64 headers, OCI content hashes and sizes, image architecture,
loaded/exported filesystem equivalence, baked versions and real HTTP responses
from local containers for A and B on the same port. It verifies both intentional
failure modes and a nonmatching-host response. An env version override cannot
alter the served version. Only the owned tag is inspected: `Os=linux`,
`Architecture=arm64` and exact
ordered `RootFS.Layers` equality with exported `config.rootfs.diff_ids`.
Verification containers and the unique temporary Buildx builder are removed
on success, failure and cancellation; versioned image tags and layouts remain available for reproducibility. Results,
digests, layer sizes, actual responses and compiler version are recorded in
`local-verification.json`, written only after verification and cleanup succeed.
A failed attempt retains partial output for diagnosis without a successful report.
No native Docker credentials or account configuration are copied.

`AppsSmallLayoutFixtureTests` checks existing/unsafe input refusals, a real
Buildx parser failure and container cleanup after actual HTTP mismatch/local
verification failure. Set `WENDY_E2E_APPS_VERIFIED_SMALL_ROOT` to a successful
output root plus the same Docker references/reserved port to run those controls
through the normal harness with `--filter AppsSmallLayoutFixtureTests`.

Point a separate authorized official-harness run at the new `A`, `B` and `fail`
paths through `WENDY_E2E_APPS_LAYOUT_A`, `_B` and `_FAIL`. Keep the old large-image
inputs and results unchanged. No test assertion is relaxed for the small fixture.
In particular, a successful terminal receipt is not a workload response, and
the publication metadata case still requires the full ListArtifacts result.

## Sustained encrypted upload

For the registry timeout regression, create a separate large **single-layer**
layout from verified A. This preserves the real HTTP filesystem and baked
version while adding incompressible file data; it does not deploy anything.

```sh
WENDY_E2E_APPS_PREPARE_LARGE_BASE=/absolute/verified/A \
WENDY_E2E_APPS_PREPARE_LARGE_OUTPUT=/absolute/new/large-layout \
  bash swift/Scripts/E2ETest.sh --no-managed-agent --no-parallel \
    --filter AppsLargeLayoutPreparation
export WENDY_E2E_APPS_LAYOUT_LARGE=/absolute/new/large-layout
```

Run this offline preparation on macOS with its system `bsdtar` and `gzip`.
The output must not exist or be inside the base. Swift verifies descriptors,
streams random padding and stages a single-layer layout before atomic
no-replace publication. Archive entries are copied in layer order without
extracting the source; original bytes, modes and metadata are retained, and
later entries preserve the final overlay contents. Whiteouts are refused.
Descriptor hashes/sizes, rootfs diff ID and history are updated together.
Padding defaults to 48 MiB; `WENDY_E2E_APPS_PREPARE_LARGE_PADDING_MIB` accepts
32–256. The result prints the output path, descriptors and padding digest.
No Cloud, Docker or device is contacted. `AppsLargeLayoutFixtureTests` uses
`WENDY_E2E_APPS_OCI_LAYOUT` pointing to the verified small A layout for its
independent offline controls.

The normal Swift declaration uses `AppsPublishNetworkFixture.swift` to run the
real CLI and record **only its PID's** nettop TCP counters in naturally flushed
sample batches. The observer changes no transport,
speed, authentication or product response. Nettop's original sample timestamps
establish duration; buffered line-arrival times do not. The spec requires bulk
progress beyond 30 seconds, a successful receipt and matching fetched manifest,
and one large image layer. Too-fast or unobserved transfers cannot pass as this
regression. macOS/nettop and the large layout are explicit fixture capabilities;
a Linux CLI runner skips this observer-dependent declaration. Other publication
and listing declarations remain portable within their normal fixture contract.

The long publish has a finite 300-second guard. Select a size suitable for the
ordinary uplink (32–256 MiB padding is supported); a successful short upload
alone does not establish the timeout regression. Keep all original fixtures
and historical upload evidence separate.
