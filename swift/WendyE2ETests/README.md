# WendyE2ETests

Swift end-to-end tests for the Wendy CLI and Wendy agent. This package runs the
real `wendy` binary, records every shell command, and writes artifacts for local
debugging, CI, and AI review.

The harness is currently separate from the `.github/ci-tests/` integration
suite. Over time, overlapping integration coverage is expected to move into
Swift E2E specs so orchestration, assertions, artifacts, and reporting can live
in one place.

## Quick start

Building the CLI requires Node.js 22 and npm on the CLI machine's `PATH` for
the embedded UI. CI installs them on the runner. If `WENDY_E2E_CLI_ADDRESS`
selects a remote CLI host, install them there and make them available to its
SSH login shell. The harness checks this before building.

From `swift/`:

```bash
make e2e-test
make e2e-analyze
make e2e-reference
```

`make e2e-test` builds the managed CLI into `go/bin`, runs the Swift E2E tests
locally, and writes attempt artifacts under `Build/e2e`. It expects a Wendy
agent to already be running on the local machine. `make e2e-analyze` aggregates
attempts, runs the AI review step, renders the HTML report, and opens it locally
when supported. `make e2e-reference` renders reference documentation from the
E2E test source and opens it locally when supported.

You can also run only the individual analysis stages:

```bash
make e2e-aggregate
make e2e-review
make e2e-report
```

From this package, run the test target directly when you do not need the full wrapper:

```bash
swift test --filter WendyE2ETests
```

## Common workflows

The direct Stagefile LLB journey is opt-in through
`WENDY_E2E_LLB_DOCKER_ROOT=/absolute/private/docker-root`. It requires a local
Linux CLI, per-test isolation, serial execution and a separate mount namespace
with a private Docker daemon at its standard socket. The fixture verifies the
daemon root before resource mutation and uses private Docker/Buildx configuration.
Preload the exact Python base from `Examples/IsolatedServices/api/build.stagefile.lock.yaml`
and the BuildKit digest in `.github/ci-tests/stagefile-llb/fixture.py`.
Select only `builds and rebuilds a locked Stagefile through direct LLB`.
It builds a standalone copy, checks the loaded ARM64 image and exact source,
serves its real HTTP API, edits/rebuilds, and checks the new payload while the
first image and an independent sentinel keep serving. Stagefile, lock and manifest stay
unchanged; teardown removes only its containers, tags, builder and volume.
Container HTTP probes use loopback inside `--network none`; no host ports,
auth or target Agent are required. A managed instrumented Agent may still be
started by the normal runner to retain the canonical coverage scope.
Without the opt-in or on another platform these specs skip before setup.
Offline fixture controls: `python3 ../.github/ci-tests/stagefile-llb/fixture_test.py`
from `swift/`. Runtime packet preparation and actual Linux execution are separate.

The local Docker-target journey reuses that same private daemon opt-in and
pinned Python base (no additional supervisor or BuildKit container is created).
Select only `runs and replaces a finite app on the local Docker target`.
It executes `wendy run --device docker` twice, checking exact application output
on each stream, clean finite exit, built image/source and container identities,
replacement, unchanged project inputs and an unrelated live HTTP sentinel.
Only natural completion is asserted; provider Ctrl-C/SIGTERM can leave apps running.
The normal scenario after hook removes only the fixture's containers, images,
project and private configuration. Offline controls:
`python3 ../.github/ci-tests/docker-target/docker_target_test.py` from `swift/`.
Compose remains a separate prerequisite-dependent case; this spec needs no plugin.

### Run a single test or suite

From `swift/`:

```bash
bash Scripts/E2ETest.sh \
  --output-dir ../Build/e2e \
  --filter "wendy device info"
```

Repeat `--filter` to pass multiple test filters.

The project-authoring journey has two local POSIX terminal specs: manual
WendyOS initialization and service-scoped capability editing with discard,
declined save, and confirmed save. Run just those with:

```bash
bash Scripts/E2ETest.sh --no-managed-agent --output-dir /path/to/evidence \
  --filter "runs the interactive project wizard" \
  --filter "discards then reviews and saves a service capability interactively"
```

They require a local POSIX CLI and per-test isolation; other transport/isolation
modes skip before scenario setup. The wizard also requires Python 3.11+ for
parsed package metadata and checks it before any fixture writes. They use
isolated per-test homes and scenario-owned setup/cleanup. The editor
copies the existing two-service Python fixture and verifies manifest bytes,
service scope, source bytes, file types, and permissions in fresh CLI processes.
The init flow supplies the target explicitly and chooses the remaining options through
the real wizard; it uses the manual scaffold without fetching a template catalog.
Neither spec requires auth, a device, or a running Agent.

The session's capture-only PTY method has no interactive input callback.
`.github/ci-tests/project-authoring/pty_driver.py` supplies prompt-driven input
with a 44-by-140 terminal, eight-second prompt bounds, and a forty-second child
deadline. It retains the scenario environment (including coverage), records the
actual exit, and terminates/reaps its own child on failure or cancellation.
It answers the CLI's background-color/cursor queries as they arrive. Completion
requires the actual exit and generated files, without a final output-banner wait.
Cleanup terminates the owned process group on every path, escalates to KILL within
two seconds, and requires both leader reaping and group disappearance. Scenario
teardown verifies those receipts and removes its unique project tree. Prior sandbox
config bytes stay in a private backup; recorded state contains only mode/hash metadata.
Before fixture writes, setup rejects redirected, multiply linked, foreign-owned,
or shared-writable config paths. Saved manifests must remain regular owned files;
only their content digest is exempted from the full type/owner/link/mode comparison.
Manifest observation checks the opened file's type, owner and single link before
reading any bytes. A rejected path stops the scenario before fresh CLI inspection.
New fixture config directories/files use 0700/0600, including with a 0002 umask;
accepted pre-existing config modes are preserved.
Its process controls run independently of product behavior with
`python3 ../.github/ci-tests/project-authoring/pty_driver_test.py` from `swift/`.

The first-app Python scaffold checks (default parsed build settings and optional
installation) require Python 3.11+ on the CLI machine. They check this prerequisite
before scaffolding and report how to select a supported `python3` on `PATH`.
CI selecting either check must provision that interpreter. The optional installation
check additionally needs an offline wheelhouse and venv/ensurepip tooling.
Provision the wheelhouse once in an isolated fixture directory, then pass its absolute path
on the CLI machine as `WENDY_E2E_PYTHON_WHEELHOUSE`:

```bash
python3 -m pip download --no-cache-dir --only-binary=:all: \
  --dest /path/to/isolated/wheelhouse hatchling==1.27.0
WENDY_E2E_PYTHON_WHEELHOUSE=/path/to/isolated/wheelhouse \
  bash Scripts/E2ETest.sh --output-dir /path/to/evidence \
    --no-managed-agent --filter "installs and runs the generated Python"
```

The spec creates a per-test virtual environment, installs with `--no-index`, and
runs the installed console script outside the source tree. Without that fixture,
only this installation spec is skipped; parsed build settings remain covered.

The signed-out MCP quickstart runs with a local managed Linux Agent at a
loopback address. In a disposable Ubuntu guest, the deployment and diagnosis
case also uses Docker/Buildx, containerd, and the default Agent port 50051.
The test owns the HTTP app, image tags and builder it creates. Run both cases
with the existing source-build fixture enabled:

```bash
WENDY_E2E_SOURCE_BUILD=true bash Scripts/E2ETest.sh --managed-agent --coverage \
  --device-address 127.0.0.1:50051 --isolation per-test --no-parallel \
  --filter "validates a project on a signed-out loopback connection" \
  --filter "deploys and diagnoses a running app over MCP"
```

To exercise discovery of app-provided tools on Linux ARM64, stage the 29 wheels from
`Support/RobotCompanion/requirements.lock` in a dedicated directory. With CPython
3.12 on Linux ARM64, run the following from `swift/WendyE2ETests`:

```bash
python -m pip download --only-binary=:all: --require-hashes \
  -r Support/RobotCompanion/requirements.lock -d /absolute/path/to/wheels
```

The builder also needs the digest-pinned image in `Support/RobotCompanion/Dockerfile`.
Port 8091 must be free. The before hook stages the shipped RobotCompanion under a
unique app ID alongside a separate HTTP peer. One stdio session follows the app's
tool catalog through deployment, disconnect, reconnect and removal. A direct MCP HTTP
request reads its display message while disconnected, and the peer's HTTP response
identifies its process throughout. The recorder keeps the protocol and independent
observations in `app-tools.jsonl`. Run the case from `swift/`.

```bash
WENDY_E2E_SOURCE_BUILD=true WENDY_E2E_MCP_COMPANION_WHEELS=/absolute/path/to/wheels \
  bash Scripts/E2ETest.sh --managed-agent --coverage --device-address 127.0.0.1:50051 \
  --isolation per-test --no-parallel --test-timeout 900 \
  --filter "discovers app tools and preserves their state across a device reconnect until app removal"
```

On the same fixture, select `--filter "diagnoses and recovers one app while its peer stays running"`
to exercise two owned HTTP apps. This scenario checks bounded exec output and
the identity of a timed-out process before restarting the target. It observes
both HTTP process identities across restart, stop and recovery.

To replay the connected Linux compatibility regression on a managed Ubuntu
Agent, add `WENDY_E2E_KNOWN_MCP_DEFECTS=1` and select
`--filter "accepts a Linux project on the connected Linux Agent"`. The case
expects the valid Linux Dockerfile project to pass the device check.
[WDY-4442 — MCP project_validate rejects Linux projects on Ubuntu Agents](https://linear.app/wendylabsinc/issue/WDY-4442/mcp-project-validate-rejects-linux-projects-on-ubuntu-agents).

The default deployment case verifies HTTP readiness, inventory, command output,
exit status and app inspection. Log collection has a separate known-defect case.
On a healthy app with retained records, the default ten-second collection can
return `TIMEOUT`. Reliable collection and severity filtering remain unverified.
To replay both original log expectations in one scenario, run:

```bash
WENDY_E2E_SOURCE_BUILD=true WENDY_E2E_KNOWN_MCP_DEFECTS=1 \
  bash Scripts/E2ETest.sh --managed-agent --coverage \
    --device-address 127.0.0.1:50051 --isolation per-test --no-parallel \
    --filter "collects and filters logs from a running app over MCP"
```

The replay expects the fresh INFO stdout marker in the default result and the
matching ERROR stderr marker in the error-filtered result. A tool error fails
the scenario on that call. [WDY-4443 — MCP log collection intermittently fails at its ten-second limit](https://linear.app/wendylabsinc/issue/WDY-4443/mcp-log-collection-intermittently-fails-at-its-ten-second-limit).

### Record and download device-local telemetry

The `wendy data record` and `wendy data download` suites run automatically with
a sequential, per-test local Linux CLI and a wrapper-managed Linux Agent at
an explicit IPv4 loopback address. The wrapper gives the Agent a private
episode store beneath the attempt directory. The tests require an empty
inventory, record only the built-in telemetry source, and delete their own
episode ID. The download spec checks the sealed manifest, payload sizes and
SHA-256, preserves a completed copy and resumes a staged telemetry prefix.
Use `--managed-agent --device-address 127.0.0.1:50051 --filter "a telemetry episode"`
with `E2ETest.sh` to select both cases on the Ubuntu runner.

The two `offline telemetry campaign` cases use the same managed store. They
deploy a telemetry plan with manual upload and `--skip-cloud-registration`,
disarm it, and redeploy an edited trigger. One verifies that the plan stays off.
The other arms the revised plan, triggers it manually and waits for the Agent
to seal its ten-second recording. It removes the plan, downloads the preserved
episode, and checks the campaign revision, trigger, health samples and payload
checksums. Campaign episodes also include the built-in application-record
source. Select both cases with `--filter "offline telemetry campaign"`.

### Record and reopen the virtual camera

On the qualified Ubuntu media guest, select `records and reopens a camera with distinct verified episode frames`
with `WENDY_E2E_CAMERA_EPISODES=1`, sequential per-test isolation, a managed Agent and
`--device-address 127.0.0.1:50051`. The camera owner provisions and restores the
loopback module. The scenario uses the pinned phase feeder, observes raw pixels
between captures, then decodes both episode downloads. The attempt's
`e2e-camera-<UUID>/` directory retains command exits, holder identities, raw
frame hashes, downloads, verification results and the cleanup receipt.

### Export durable records from an entitled app

In the private Ubuntu container runtime described under the managed HTTP app
specs, set `WENDY_E2E_APPLICATION_RECORDING=true` and select
`--filter 'exports and reclaims a durable application recording'` with
`--managed-agent --device-address 127.0.0.1:50051 --isolation per-test --no-parallel`.
The guest needs Go, Docker Buildx and containerd. The fixture builds a small app
from the checkout's generated recording types and the WendyRecording example's
`samples` entitlement. The app sends synthetic temperature batches through its
injected stream socket. The operator checks retained IDs, exact retry and
conflicting-content acknowledgements, CRC32C frames, sample bytes and timing,
and exports a later record after removing the app. The attempt keeps its
operator files and sender receipts in `recording-exports/<app-id>/`.

With the same runtime and opt-in, select
`--filter 'correlates application records before the trigger and during the episode drain'`.
The app sends a batch before a manual campaign trigger and a second after the
episode reports `draining`. The operator downloads the sealed episode and checks
both batches against their sender receipts, the application source count, and
the manifest’s pre-trigger and post-capture timestamps. The attempt retains the
download and the synthetic journal segments alongside the receipts.

### Local virtual camera

The camera-view stdout scenario uses the local managed Agent and an exclusively
owned v4l2loopback 0.15.4 camera on the qualified Ubuntu ARM64 guest. Set
`WENDY_E2E_V4L2_OWNER` to the absolute path of the fixture owner's mode-0600
`camera-owner.json` inside its root-owned mode-0700 directory. The fixture
provides the current boot ID, module digest, unique card label and device number
for `/dev/video63`, plus GStreamer with OpenH264 and the H.264 parser. The
scenario verifies the journal, feeds known YUYV frames and observes the same
producer while raw viewers join, cancel and reopen alongside an encoded viewer.
Run sequentially with per-test isolation. Without the owner setting the case
is skipped.

The IP-camera viewer scenario uses the same local, sequential, per-test managed
Agent. Set `WENDY_E2E_IP_CAMERA=true` inside the private ONVIF/MediaMTX fixture.
The owner supplies a root-only journal and ephemeral password in
`/run/wendy-e2e-ip-camera`, a single veth-connected camera, and a known
four-phase H.264 stream. The scenario checks anonymous RTSP rejection, pairs
through the CLI, views by stable ID, and independently decodes advancing frames.
Its teardown forgets only the login it attempted. The outer owner disposes of
the private peer, credentials and Agent state when the namespace exits.

### Collect Go source coverage

Local coverage is opt-in. CI collects Go coverage in direct nightly (03:17 UTC)
and manual runs of **Swift E2E Tests**. Main push/build and reusable Build/release
calls run without coverage, including manual Build dispatches. For example,
collect two local CLI tests:

```bash
bash Scripts/E2ETest.sh --coverage --no-managed-agent \
  --output-dir ../Build/e2e \
  --filter "prints CLI and system information" \
  --filter "prints JSON info for automation"
```

Use `--managed-agent` on an isolated Ubuntu host to include the managed Go
Agent. Existing device Agents are never replaced; CLI-only runs explicitly
record the Agent as uninstrumented. Remote CLI transport and managed macOS
Agent coverage are currently unsupported. `WENDY_E2E_COVERAGE=true` is equivalent
to `--coverage`; combining coverage with `--parallel` is an error.

The runner builds dedicated binaries under the attempt's `coverage/bin`, leaving
ordinary build outputs alone. Both coverage and ordinary mode use one normal
sequential Swift suite invocation and its native xUnit output. Coverage is owned
by `CLIAndAgentScenario.run`: the managed Agent resets before scenario setup and
exports after all scenario-owned hooks, body and teardown, including partial
setup failure cleanup. All CLI sessions in that scenario share its recorder's
native coverage directory. The current product suite uses one scenario per
command-bearing test; overlapping or repeated intervals are rejected.

The managed Agent is started and checked for readiness before measurement. It
stays alive through interval export and attempt finalization. Background Agent
activity during a scenario interval is included; Swift process startup/discovery,
Agent initialization and Swift-only work outside scenarios are excluded. Its
private Unix socket control and CLI invocation receipts exist only in
`e2e_coverage` builds. Skipped tests and Swift-only controls have no interval and
retain skipped/no-data labels from native xUnit. A fatal suite-process crash stops
the remaining suite; the durable active receipt permits best-effort Agent export,
but interrupted/unexecuted work is explicitly incomplete, never inferred passed.
Suite capture completeness is retained in the existing `coverage/source.json`;
no separate runner or test-list/XML assembly is used.

The issued-mesh fixture can supply exactly two measured guest Agents to the
same scenario boundary. For its single publisher/withdrawal case on Linux,
`WENDY_E2E_ISSUED_MESH=true WENDY_E2E_MESH_AGENT_COVERAGE=true` with
`--coverage --no-managed-agent` builds the normal covered Agent beside the CLI.
The fixture consumes that binary for both measured boots. Pass its owned
`MeshAgentCoverageAdapter` to `run(mesh:)` only in this mode. Roles A and B
reset before setup and export after teardown while both Agents are alive. Each
acknowledgement binds the owned channel, generation, measured boot, PID, birth
ticks, executable and source. Both exports and every CLI invocation must match
the flat native directory. Equal guest PIDs are valid across boots. Counter
basenames must be unique. Imports take only explicit socket exports; guest
bootstrap, retirement and exit directories remain outside the interval.
An incomplete pair contributes no profile. The ordinary CLI-only mesh uses its
existing binaries and supplies no adapter.

The focused Ubuntu Agent restart spec sets `WENDY_E2E_AGENT_LIFECYCLE=true`.
With its exact filter and the normal sequential covered managed build, the test
starts two Agents in succession against its private store and loopback endpoint.
The scenario registers each child before exec and keeps its normal-exit counters
in the test directory. Both process receipts include the observed executable hash,
PID, start ticks and reaped exit. Collection and aggregation require the passing
case and reconcile both lifetimes with all CLI starts and native counters. A
failed or interrupted restart contributes no lifecycle profile.

The local binary upload case uses the same lifetime receipts. In the private
Linux container runtime, set `WENDY_E2E_AGENT_BINARY_UPDATE=true` and
`WENDY_E2E_MANAGED_HTTP_APP=true`, and pass the filter
`wendy device update../.uploads a local binary when requested`
with sequential per-test isolation, coverage, a managed build and device
`127.0.0.1:50051`. Build both Agents from the checkout with the same coverage
flags. The replacement carries a distinct Go linker build ID. The scenario runs
a private installed copy, reaps its update-triggered exit, and starts the installed
path once while the CLI reconnects. It checks both the running executable and
the serving Agent's digest, the two still-running app tasks, and persisted bytes
after an ordinary app stop/start. The disposable namespace needs the lifecycle
identity probe and the managed HTTP fixture's containerd socket and cached image.

Native files use `observations/<suite>/<test>/coverage/go/`. CI packages these
paths, plus startup native evidence, losslessly in `coverage/go-native.tar.gz`.
Ordinary tar hard links store byte-identical metadata once while restoring every
test's original paths. From the downloaded attempt directory:

```bash
tar -xzf coverage/go-native.tar.gz
sha256sum -c coverage/native.sha256
```

Standard Go coverage tools work on the unpacked directories. Aggregation's
run-level `coverage/coverage.out` combines test evidence by source with Go's
`covdata merge -pcombine`, so shared CLI/Agent packages have one denominator.
Percentages use covered statements divided by statements, including zero-hit
packages linked into the measured binaries. They are never averages of tests.
This is platform-specific coverage of linked main-module Go packages; third-party
dependencies, unlinked packages and non-Go source are outside its scope.

Execution records source/build provenance in `coverage/source.json`, interval
receipts in `coverage/tests.json`, and native metadata/counters under
`observations/<suite>/<test>/coverage/go/`. The existing shell/Make entry points
only coordinate execution; their private `_capture` CLI calls perform collection
in Swift. There is no separate public coverage command family. The managed Go
Agent resets once before each scenario and exports after its cleanup, while
still alive; all sessions of that scenario share an interval. Ordinary builds omit
the instrumentation hooks. Missing counters, crashed participants and timeouts
remain explicit incomplete evidence, without hiding the original test failure.

### Aggregate, then display

With the matching source checkout, use the existing aggregation command:

```bash
swift run swift-e2e-testing aggregate --package-dir . --output-dir /path/to/runs \
  /path/to/swift-e2e-tests.RUN.TARGET.0001
swift run swift-e2e-testing report --run-dir /path/to/runs/swift-e2e-tests.RUN
```

`aggregate` saves per-test participant/completeness summaries, derives per-attempt
source totals, and computes one consolidated native
source union with standard Go covdata `-pcombine`; it never averages percentages.
It verifies source identities, immutable revisions and linked file/package scopes
before combining attempts. Uncollected attempts/targets are explicitly listed as
`not-collected` and do not invalidate a compatible collected union. A requested
capture missing provenance/counters remains `incomplete` and fails aggregation;
new runner metadata records `coverageRequested` even when preparation fails.
Capture records and execution exit status remain
unchanged by derivation, so restoring matching source/evidence permits a clean
retry. Derived participant states are saved in summaries and test coverage
metadata. Incompatible evidence is incomplete, not a smaller successful
denominator. The run's `coverage/summary.json` saves totals and scope;
`coverage/coverage.out` is its one overall profile. Generated Go files and test-only
hooks are excluded by file from derived handwritten-source totals. Native data
remains lossless. Non-Go and unlinked source are outside the overall build scope.

A CLI-only attempt can contribute to the run-level CLI+Agent total when both
use the same revision, source identity, atomic counter mode and Go build information
for the covered CLI. Each attempt records the SHA-256 of its own executable.
Separate checkout paths can change those bytes in an untrimmed build. The build
comparison ignores only the local executable path printed by `go version -m`.
The reference is an actual passing CLI+Agent profile. Its CLI package, file and
weighted block subset must match the CLI-only build. Each attempt supplies its
own validated passing intervals. A failed interval contributes zero to this
union and its recorded error remains in the report.

Aggregation compacts each input attempt in place: binaries (after recording
hashes/settings) and reproducible per-test profiles are omitted, while native
files use standard `coverage/go-native.tar.gz` with hard links for repeated
metadata. SHA-256 manifests are verified before originals are removed. Restore
original paths inside the downloaded raw attempt with:

```bash
tar -xzf coverage/go-native.tar.gz
```

Reaggregation reads an existing native archive in scratch space, so it requires
no new test execution or permanent unpack. Supply all raw attempts for a run
when reaggregating coverage; use a fresh output directory for a subset. The
aggregate stores `coverage/coverage.out` and `coverage/functions.txt` for the run.
For multiple targets it also merges attempts by target under
`coverage/targets/<target>/`. For multiple attempts it retains the individual
profiles in `attempts/<target>/<attempt>/coverage/`. A
single-attempt run shares its run artifacts with that attempt and target.

Report reads saved totals and renders `source.html` for complete run and target
profiles. Hover or focus a target row for the source report and plain-text
function list. To generate a missing function list, reaggregate the attempts.
If a source refresh fails, report preserves the previous page and omits its link.
Diff appears in comparison mode. Older runs can display saved totals even when
the matching source checkout is unavailable.

For split checkouts, pass `--repo TESTED_REPO` to aggregate, review, and report.
Report uses the measured Go source for source views and
`TESTED_REPO/swift/WendyE2ETests` to join Swift tests to outcomes and recordings.
`--tests-dir` can narrow that source selection. When attempts record a revision,
report checks the selected checkout revision and verifies the selected
`*Tests.swift` files against its Git blobs before joining test cards.
Changes elsewhere in the checkout do not affect this check. Templates, prompts and executed
tools come from the trusted `--package-dir`. The review harness starts in the
trusted tooling repository. The workflow materializes the tested revision,
including a synthetic merge, from validated raw Git blobs without running
checkout or archive filters.

### Optional Git comparison

Aggregation uses the same Git range convention as optional AI `review --diff`:

```bash
swift run swift-e2e-testing aggregate --package-dir . --output-dir /path/to/runs \
  --diff origin/main...TESTED /path/to/swift-e2e-tests.RUN.TARGET.0001
```

`BASE...TESTED` resolves an immutable merge base; `BASE..TESTED` uses the explicit
base. TESTED must match the recorded run revision. Reaggregate with another base
to change the comparison without rerunning tests. The run saves revisions,
source/profile identity, metric results and spec entries in `diff.json`
and `coverage/summary.json`. No patch, patch archive or whole-patch AI prompt is
stored. The unreleased earlier patch-file/reference-comparison interface has
been removed; full reference generation remains independent.

Changed-code coverage uses `git diff --unified=0` new-side added/changed line
ranges intersecting Go coverage block spans. Each block's statements count once;
a block is covered when its counter is positive. **This is a block/line overlap
approximation:** comment or formatting edits inside a block may count, and whole
blocks (including several blocks on one physical line) contribute. No semantic
Go lexer or AST filter is used. Removed lines, `_test.go`, `testdata`, the
repository’s `go/internal/testfixture/` test helpers, generated files (header or
`linguist-generated` attribute), nonproduction paths and test-only
hooks are excluded. The Closed-device CLI test helper
(`go/internal/cli/closedtest/closedtest.go`) is also excluded when it is absent
from the measured binaries. Production `go/` paths such as simulator code remain eligible.
Changed eligible files absent from the measured build are explicitly incomplete;
no eligible blocks means **Not applicable**, never 100%. Wrong revisions or an
unresolvable range produce an unavailable comparison and a stderr warning,
without failing otherwise valid aggregation or changing test outcomes. This
intentional approximation replaces the old token-based metric; results need not
equal that metric.

Aggregate retains spec-comparison entries and their independent extraction status
in saved metadata. HTML displays the full current suite without Added/Changed/Removed
highlights or a Removed-spec section; those report annotations are deferred.
Optional AI review keeps its existing `--diff RANGE` behavior and can inspect the
matching repository plus recorded results; it is not required to collect,
aggregate or display coverage.

The **Swift E2E Tests** workflow collects coverage on its active Ubuntu route
only for direct nightly and manual runs. It automatically aggregates/renders
its artifact, including failed test runs.
`quiet=true` skips AI/GitHub/Slack reporting; normal reporting remains enabled by
default. `diff_base_ref` requests the optional aggregate comparison against that
base and the tested head. Omit `tests` for the full isolated Ubuntu suite. Paused
Mac, remote and Windows routes remain paused; never run the full suite on a
shared Mac. Framework checks use real instrumented Go fixtures in the Swift
`native Go coverage` and aggregate comparison suites, separate from product specs.

Set workflow `diff_base_ref` explicitly to request comparison before rendering
the artifact; an empty value leaves changed-source comparison uncollected.
Likewise, local aggregation requires explicit `--diff RANGE`. The analyzer forwards the PR range already selected for its AI review; otherwise
only explicit input requests a comparison. No push/main fallback is selected. Comparison problems remain informational labels;
there are no coverage thresholds or gates.

The previous process-per-test implementation had a measured execution cost: the E2E step took 7.6 minutes on
[main, Build run45633937865](https://github.com/wendylabsinc/WendyOS/actions/runs/45633937865)
and 18.1 minutes in
[coverage run45386626330, Swift E2E Tests](https://github.com/wendylabsinc/WendyOS/actions/runs/45386626330). These are
observed runs, not a controlled benchmark. CI coverage is now limited to direct
nightly and manual Swift E2E runs. These historical timings do not measure the
current single-suite scenario implementation.

### Test against a remote device

From `swift/`:

```bash
make e2e-test-wendy DEVICE=wendyos-raspberry-pi-5.local
make e2e-test-linux DEVICE=my-linux-box.local
make e2e-test-macos DEVICE=mac-mini.local
```

### Run legacy app integration tests

The `legacy integration tests` suite preserves parity with `go/scripts/test-ci.sh`
by deploying fixtures from `.github/ci-tests/`. It is skipped by default because
it requires Docker/buildx and a real WendyOS target. In CI, set
`WENDY_E2E_LEGACY_INTEGRATION` only in protected, non-fork workflows: the suite
deploys apps to a real device, so it must never run against untrusted pull
requests.

```bash
WENDY_E2E_LEGACY_INTEGRATION=true \
  bash Scripts/E2ETest.sh \
    --output-dir ../Build/e2e \
    --filter "legacy integration tests"
```

The two Python resource cases also run on the private managed Linux fixture
described below. The CLI host needs Python 3. Both cases run attached with restart
disabled and use the verdicts printed by the copied CI programs. A physical
device selector must resolve on the CLI host to external addresses. The single
app must also report exit code zero and termination reason `exited`. On the
managed route, both service containers must carry their own clean exit labels.
The managed fixture also checks the private Docker socket and the CPU, memory and PID
controllers, then verifies cleanup of the unique app, images and builder.

```bash
WENDY_E2E_LEGACY_INTEGRATION=true WENDY_E2E_MANAGED_HTTP_APP=true \
  bash Scripts/E2ETest.sh --output-dir ../Build/e2e --managed-agent --coverage --no-parallel \
    --device-address 127.0.0.1:50051 --isolation per-test \
    --filter 'python-resources' --filter 'python-multiservice-resources'
```

### Build and redeploy the tutorial's first Python app

Use an exclusive Linux guest with a local Docker daemon, the Buildx plugin,
containerd (default socket and namespace), runc, Python 3, curl and iproute2.
The runner and the managed Agent need permission to create containers and
inspect their processes in the guest. Start with an empty private HOME and use
the wrapper's synthetic credentials. The guest needs access to the public
Wendy template catalog, Docker Hub, GHCR and the Python package index.

```bash
WENDY_E2E_SOURCE_BUILD=true bash Scripts/E2ETest.sh \
  --output-dir ../Build/e2e --managed-agent --device-address 127.0.0.1:50051 \
  --isolation per-test --no-parallel --coverage --test-timeout 1200 \
  --filter "wendy run../.builds, deploys, and starts the current project"
```

The case initializes `python/simple-api` from the templates repository's
`main` branch and records the generated source, manifest and Dockerfile hashes.
It builds and runs two uniquely named apps. Redeploying the primary app after
editing its source must change the HTTP response and replace its process.
The peer must keep its original response and process. The fixture removes the
owned apps, images, Buildx builder and local build cache, and checks the final
inventory against the original one.

### Recover a serving app after a Dockerfile build fails

Select `preserves the serving app after a Dockerfile build fails and deploys the repaired release`
in the `wendy run` suite. Use the private native-layer guest configuration below
with a local Linux ARM64 CLI, managed Agent and available port 8000. The Dockerfile
validates a release file at build time. An invalid replacement must identify the
failed step and its cause in the CLI result and scoped build log. The installed
app must keep its image digest, listener, release bytes and HTTP instance. After
repair, the new image serves the updated bytes while a peer keeps its original
process. Both app names, their resources and their project directories belong to
the scenario after-hook.

### Recover a partial service group with `--keep-going`

Select `deploys healthy services with keep-going and completes the group after a build repair`
in the same private managed-Agent configuration. The three services in one
`wendy.json` use ports 8000–8002. The backend is missing a required Dockerfile
input, and the worker depends on it. The first detached run must report a partial
build failure and serve only the independent API. Adding the missing file and
repeating the command must bring up all three services. The case checks each
listener against its containerd task, packaged release and HTTP response, and
checks the unrelated peer after both runs. The shared after-hook owns cleanup.

### Build a selected Stagefile service

Use the isolated Linux Docker runtime described above. Set
`WENDY_E2E_STAGEFILE_DOCKER_ROOT` to that daemon’s expected absolute
`--data-root` path. Run the wrapper serially with per-test isolation and filter
`wendy build../.builds the project in the current directory`. The check requires
a private mount namespace and verifies the Docker root before acquiring any
fixture resources. The comparable Ubuntu coverage run uses the managed Agent
on loopback port 50051.

The case copies the locked `Examples/IsolatedServices` project, adds one
independent service and builds with its own Docker Buildx builder. Selecting
`worker` produces the worker and API tags. Building the full project also
produces the independent tag. Each inspection reads the actual image
entrypoint and packaged source. The scenario after hook removes its own tags,
inspection containers, builder, cache volume and temporary project and verifies
that pre-existing image tags still point to the original image IDs.

### Run the generic simulator lifecycle

On an exclusive ARM64 Ubuntu host, stage the released vm-arm64 0.21.0
`.wic.zst` (SHA-256 `f4237e58fbded13f661d9c053680ef3622fc0525a7f9fb76df13bb9354e3d762`).
The ordinary test user needs QEMU, 64 MiB AAVMF firmware, 6 GiB available RAM,
10 GiB free under `/tmp`, and free non-ephemeral loopback ports 25151–25152.
Image creation reads the public release manifests. QEMU uses user networking
and may forward the registry on port 5000. The two boots and shutdowns can
take several minutes each with software emulation.

```sh
WENDY_E2E_SIMULATOR=true WENDY_E2E_SIMULATOR_IMAGE=/absolute/path/to/image.wic.zst \
  bash Scripts/E2ETest.sh --no-managed-agent --coverage --no-parallel \
    --isolation per-test --test-timeout 1320 --filter 'restarts and removes a released generic simulator'
```

The scenario verifies both booted Agents by name, using a fresh private VM
store for the case. Coverage comes from the outer CLI. The guest runs the
Agent shipped in the image. With `--managed-agent --coverage`, the scenario
also verifies the wrapper's local Agent process and listener before setup.
Both device-info calls still select the named simulator. Only the outer CLI
and the wrapper's private Agent contribute native counters.

### Follow the ROS 2 talker/listener example

In a private Ubuntu ARM64 guest with local Docker/Buildx and containerd, select
the graph journey with the command below. It builds both locked Humble Stagefiles
from `Examples/ROS2` and installs their ROS packages. Warm the private Docker
cache with `moby/buildkit:buildx-stable-1` before the run. Use the private
mount namespace and managed Agent configuration described below for HTTP apps.
Allow at least 12 GiB free for the build and the coverage attempt.

```bash
WENDY_E2E_MANAGED_ROS2=true bash Scripts/E2ETest.sh --output-dir ../Build/e2e --managed-agent \
  --device-address 127.0.0.1:50051 --isolation per-test --no-parallel --coverage \
  --filter 'traces chatter from a talker'
```

The test follows `/chatter` across graph discovery, bounded echo and stored
service logs. A passive participant in the original domain observes both nodes
before and after app removal.

For the separate device-scoped bus journey, also set `WENDY_E2E_ROS2_DEVICE_BUS=true`
and select `--filter 'follows host-network chatter'`. It uses a separate two-service
manifest with an explicit host entitlement and the example's locked Stagefiles.
Run the test, managed Agent and private containerd in one new guest network
namespace with only loopback up. Supply the build dependencies through the owned
Docker builder. The scenario verifies that runtime boundary before deployment.
It checks DDS domain isolation, the talker's clock parameter, actual listener
receipt and both nodes' departure after removal.

### Run the app network isolation specs

`WENDY_E2E_NETWORK_APP=true` enables two serial `wendy run` cases on a private
managed Linux ARM64 runtime at `127.0.0.1:50051`. The API/worker case checks
service-name HTTP delivery before and after restart. The single-service case
checks loopback connectivity in explicit `none` and `host` modes.

Preload the HTTP fixture's digest-pinned Python image in the private containerd
store. Launch the wrapper inside a separate PID, mount and network namespace
with private state and only loopback up. The PID namespace's init process
retains the guest procfs and mount view for ownership checks. Use per-test
isolation, `--managed-agent`, and `--no-parallel`. Preflight checks containment
before Agent startup. The recorder captures the live tasks, addresses, peer
responses and cleanup. The CNI subprocess environment omits `GOCOVERDIR`, so
child-only bridge and IPAM execution supplies no native coverage counters.

### Redeploy the Stagefile tutorial after a source edit

Run the following `wendy run` cases with `WENDY_E2E_NATIVE_LAYER_DOCKER_ROOT`
set to the isolated guest daemon’s exact Docker data root. Use a local Linux
ARM64 CLI and managed Agent, serial per-test isolation, and the loopback Agent
at `127.0.0.1:50051`. The controller needs Docker/Buildx and public registry,
Python package and template access. Start its private containerd process with
umask 0022 inside the 0700 workspace. The example uses guest port 8000.

Each recipe-rebuild scenario deploys a unique copy of
`Examples/StagefileGettingStarted`, edits its HTTP message, then adds the
tutorial’s Stagefile environment setting.
The first deployment must establish an eligible native OCI layout. A missing
warm layout is reported as a fixture prerequisite failure. The case verifies
the native diagnostic, retained dependency layers, changed source and image
identity, actual HTTP and health responses, and a normal rebuild for the
recipe edit. An independently deployed peer keeps serving its original
response. Teardown owns both app names, their project directories and the
private cache, tags and builders.

The original selector, `redeploys a source edit using the warm Stagefile app layer`,
also checks that the deployed image preserves the tutorial’s healthcheck and
that the listening process runs as UID 65532. Both expectations can report on
the same deployment. The strict case currently fails on the managed Linux Agent.
[WDY-4447 Native image assembly drops Stagefile healthcheck metadata](https://linear.app/wendylabsinc/issue/WDY-4447/native-image-assembly-drops-stagefile-healthcheck-metadata) ·
[WDY-4448 Agent ignores image USER and starts the non-root Stagefile example as root](https://linear.app/wendylabsinc/issue/WDY-4448/agent-ignores-image-user-and-starts-the-non-root-stagefile-example-as)

Select `reuses dependency layers for source edits and rebuilds after a Stagefile edit`
to exercise cache reuse and invalidation independently. This case reads the
packaged app directly from the deployed image layer, the listener’s filesystem,
and the HTTP endpoint. It compares the complete observed runtime configuration
on each side across the source edit. The final deployed configuration may add
only the declared lesson revision.

Select `serves the edited Stagefile tutorial from a warm source redeployment`
for the [tutorial’s source-edit workflow](../../Examples/StagefileGettingStarted/README.md).
It verifies the initial and edited HTTP responses, health, listener identity and
packaged source. The dependency layers, recipe and lockfile stay fixed while
the application layer, manifest and serving process change. A second app keeps
its original process and response through both deployments.

### Run the HTTP app lifecycle specs

For a private Linux guest, `WENDY_E2E_MANAGED_HTTP_APP=true` enables the direct
prebuilt app scenarios, including log replay, stop/start snapshots and a volume
record surviving replacement. Run the Bash wrapper serially in the guest's
private mount namespace with private containerd, writable `/etc`, `/var` and
`/run`, and a fresh HOME. The fixture checks the wrapper's child process, its
listening socket and configuration, and the runtime namespace before app operations.
The wrapper gives the Agent a fresh telemetry store under its private config
directory. The fixture verifies that the Agent has written to an open log segment
before exercising stored replay.
The CLI selects `127.0.0.1:50051`; the service responds on its own port at
`127.0.0.1`. A URL advertised by the guest is verified against its local interfaces.
Before writing an app manifest, the managed fixture selects an unprivileged
port outside the guest's `ip_local_port_range` and probes wildcard TCP
bindability. The recording includes the selected port and observed kernel
range. The same selection applies to the second service in paired projects.
Select `watches one Compose service change` to exercise a detached watcher.
This case uses two HTTP ports and the private runtime's `ctr` to check service
task PIDs before the edit, after redeployment and after Ctrl-C.
Select `inspects grouped HTTP services` for JSON and piped plain `device top`
snapshots across a group stop and restart. This case reads both task PIDs and
their cgroup v2 counters in the private guest.
With `WENDY_E2E_SOURCE_BUILD=true` as well, select `isolates attached service readiness`
for a native two-service build. The fast and group CLI hooks run while the slow
port is closed. A signed-out MCP exec releases the slow process. The journal,
HTTP responses, task IDs and attached process-group exit are recorded together.
With the same opt-ins, select `redeploys both Compose services with the last build argument`.
Two Dockerfile services expose their baked release bytes and a third HTTP app
stays live through both deployments. The recording includes CLI arguments, input
hashes, task identities, service responses and containerd image digests.

With the same managed HTTP and source-build flags, select `diagnoses a serving project`
in the `wendy doctor` suite. It checks a prebuilt Compose project against the
private Docker socket and the explicitly selected Agent. The case exercises
manifest repair, a disconnected Docker socket, a held unreachable endpoint and
a diagnostic deadline, then checks that the original app still serves.

The managed Linux `wendy device telemetry-stream` case `streams telemetry as JSONL`
also requires `WENDY_E2E_TELEMETRY_SDK_ARCHIVE`, the absolute path to the
qualified private ARM64 SDK image archive (SHA-256
`4e6c15ae013aff152ea9972f6b44ea1605a6b0364c33ef250cb0d2bb7be1daec`).
It layers OpenTelemetry Python SDK and OTLP/gRPC exporters 1.45.2 on the
existing pinned Python image. The launcher allocates an explicit loopback
gRPC receiver port. Scenario hooks import and remove the private image.
Each app serves real digest requests while a CLI observer verifies its logs,
server spans and cumulative metrics. Both observers exit before app cleanup.

For the local device dashboard journey, also set `WENDY_E2E_DASHBOARD_PYTHON`
to the absolute Python executable in a guest virtual environment with
`pyte==0.8.2` and `wcwidth==0.2.13`. Select the local dashboard suite's
`shows a live device dashboard` case. It uses a real PTY, a single-container
HTTP app for the Agent's CPU and memory sampler, and a second prebuilt HTTP
app. Both CLI processes inherit the scenario's normal coverage environment.

The same Python and managed HTTP opt-ins enable `diagnoses and restarts a service group in interactive top`.
It uses the prebuilt two-service project and a peer. The PTY transcript records
the host refresh, selected ports and logs, and the service-row stop and restart.

```bash
WENDY_E2E_MANAGED_HTTP_APP=true bash Scripts/E2ETest.sh --managed-agent \
  --device-address 127.0.0.1:50051 --isolation per-test --no-parallel --coverage \
  --filter 'restarts a prebuilt HTTP app' --filter 'keeps persisted data across app restart'
```

On the same managed Linux fixture, select `--filter 'removes a shared volume after confirmation'`
to exercise two apps sharing data across different mount paths. The test declines and confirms
named-volume removal through the terminal and checks a third app's private data throughout.

`WENDY_E2E_HTTP_APP=true` opts into uniquely named real-device app fixtures
from `.github/ci-tests/http-app-loop`. Select an explicit WendyOS device and
per-test isolation. Supply a dedicated single-account auth fixture without refresh
or registry credentials before starting the runner. This fixture accepts plain dotted LAN hostnames or IPv4
addresses only; it rejects cloud/provider/VM/socket selectors, explicit ports,
credentials and unsupported IPv6 forms before scenario setup or inventory.
The CLI host needs Python 3, curl, and OpenSSL. Before
any Wendy command, the fixture reduces the copied single-context auth config
to its held certificate/key and saved device pins. It removes OAuth/API tokens,
refresh tokens, DPoP/service-account material and renewal endpoints, then checks
the actual X509 validity locally. Expired or not-yet-valid certificates fail
before device access. Remaining signed validity must exceed the maximum
15-minute CLI renewal margin plus the enforced test timeout and 60 seconds of
runner shutdown grace. These fixtures require `--test-timeout` between 1 and
300 seconds; the runner exports its actual normalized bound. An ambient
`WENDY_AGENT_SOCKET` is refused before scenario setup because it overrides the
explicit device. No test refreshes a copied session. Private source auth files
remain unchanged.

The prebuilt Compose cases pin a small official Python multiarch image by
immutable digest, then run the HTTP payload through Compose's `command` array.
They need no local or remote builder. Cleanup removes only the exact app;
the public immutable image remains shared device cache content and is never
deleted by the fixture. Runs explicitly skip Cloud app registration and never
consent to changing the builder role. Every fixture CLI command sets the
supported `WENDY_RUN_NO_CLOUD_FALLBACK=1` setting; failed primary LAN resolution
must not query Cloud. Build-host resolution is explicitly exempt from that
setting, so both remote-builder negative specs are deferred with full bodies.
No product routing or security behavior is changed by this harness setup.

```bash
WENDY_E2E_HTTP_APP=true bash Scripts/E2ETest.sh \
  --no-managed-agent --agent-os wendyos --test-timeout 300 \
  --device-address my-device.local \
  --cli-auth-config /private/path/e2e-auth.json \
  --filter "prebuilt HTTP"
```

The HTTP assertions verify app identity and payload version, a live reported
endpoint, inventory identity/state/port, endpoint closure after stop, and a new
process instance after restart. Detached start must report unchecked readiness.
With the HTTP app fixture enabled, Swift Testing checks the companion version on
every run. Compose inventory currently reports `latest` for the declared `1.0.0`.

To observe a running app from a separate Cloud CLI home, enable both
`WENDY_E2E_HTTP_APP` and `WENDY_E2E_CLOUD_READ_ONLY`, supply the enrolled-device
fixture described below, and select `lists a running HTTP app deployed over LAN`.
The reserved LAN address must already be pinned to the Cloud asset's principal.
The LAN CLI and Cloud observer share one scenario recording and coverage interval.
The Cloud-selected inventory must identify the deployed app, running state and
HTTP port. The command recording shows which transport the CLI selected.

For a broker-only observer on a local Mac, also set
`WENDY_E2E_CLOUD_BROKER_ONLY=true`. Select the same three populated reads
with repeated filters:

```sh
--filter "lists a running HTTP app deployed over LAN" \
--filter "replays recent errors from the selected HTTP app" \
--filter "lists the same populated volume and owning app as the LAN device"
```

Before deployment the fixture verifies the process sandbox, the pinned target
and the target's live Bonjour service port. This profile supports direct Agent
ports 50051 and 50052 and their TLS successors (through 50053), and a Cloud
endpoint on port 443. It requires a principal-bearing Bonjour advertisement.
Only the populated observer command runs under the port restriction. Its exit
status must be zero and its entire route output must be the selected device's
tunnel notice. The ordinary fixture allows the CLI's usual LAN/tunnel race.
Other CLI platforms explicitly skip the broker-only selection.

The everyday update/log batch uses the same prebuilt service. Select the exact
test-name filters `replays owned stdout`, `limits stored replay`,
`keeps serving after output`, `redeploys changed HTTP`, and
`preserves the working HTTP`. The replay cases compare actual request markers
from both streams, app and severity filtering, and recent versus older matching
batches. `--tail` counts batches, not JSON lines. The pressure case writes a
bounded 2 MiB per stream without a log reader and requires the same process to
keep serving HTTP. It does not prove unlimited output handling or attribution
of Agent events from a crash-loop that emits no stdout; the latter remains
uncovered. Changed runtime configuration must change the served payload version
and process while preserving a second owned app. Invalid-manifest preservation
is checked before deployment, followed by a repaired successful redeploy; it
does not assert rollback after an accepted replacement starts or crashes.

Five source-build positive specs retain complete bodies but remain disabled:
the available test Jetson lacks BuildKit and the CLI host has no container
builder. Their same-device `--build-host` path also rejects `--wait-ready`.
No fixture installs or enables a builder. A claimed ready result must satisfy
the declared TCP probe immediately; only unchecked detached startup may retry.
If source deployment may have imported an image but no container exists,
cleanup fails loudly with the exact app/repository because app inventory alone
cannot establish image absence. It never prunes shared device caches.

The same opt-in allows selective real-device checks filtered by
`rejects a missing application and preserves`. The unavailable-builder and
unsupported remote-readiness cases remain deferred because the supported
no-fallback setting exempts build hosts. Use a trusted hostname or saved
identity binding; a bare IP may be refused by identity verification.

For the offline no-Cloud contact control, point `WENDY_E2E_CONTROL_CLI` at a
locally built CLI and run `test_lan_no_cloud.py` with Python's unittest runner.
It uses only synthetic credentials, an unreachable loopback Agent, and a local
Cloud contact counter, including an unset-guard positive control.

### Chat with local Ollama

The two headless `wendy chat` cases exercise separate real CPU generations. One compares
streamed text and usage to the model's HTTP/SSE response. The other sends SIGINT
to the running Wendy process after its first nonblank text and checks partial
usage, connection closure and the terminal cancellation event.

For a focused run in the isolated Ubuntu ARM64 coverage guest, set
`WENDY_E2E_LOCAL_CHAT=true` and `WENDY_E2E_LOCAL_CHAT_PAYLOAD` to the absolute
path of the reviewed CPU archive (SHA-256
`b939da40455b5a12d33edb899fc964e287fe7bf655bd85867af7a16c192ea0f1`). It
contains Ollama 0.40.13 and Qwen2.5:0.5b. The local root-operated test supervisor
needs systemd, unshare, tcpdump with immediate delivery, iproute2, Python 3.12
and the managed CLI on PATH. Run the two cases sequentially with per-test
isolation. Each service has four CPUs, an 8 GiB memory cap and a 540-second
lifetime. Each CLI turn has 180 seconds. The unprivileged model and CLI have
separate PID/mount namespaces and chroots, and share only the private loopback
network. The harness retains raw PCAP, NDJSON, process exits and signals in each
case's recording directory. Coverage mode exports the CLI's actual native files
into that case's standard collector interval.

For the workspace-read qualification, set `WENDY_E2E_LOCAL_CHAT_READ_VALUES` to
two different fresh lowercase UUIDs separated by a comma before dispatch. Select
`--filter 'reads a fresh workspace value'`. Both serial cases use the developer
profile and the same prompt, each with its own read-only `fixture.txt` and fresh
conversation. The wire observer compares the structured call, CLI result and
subsequent provider request with that case's file value. Retain both first
outcomes and per-case CLI and MCP-child counters.

The interactive case additionally requires `WENDY_E2E_LOCAL_CHAT_INTERACTIVE=true`
and the pinned pyte 0.8.2 and wcwidth 0.2.13 wheels beside the CPU archive.
The test operator uses these wheels to read the isolated terminal screen.
The interactive client starts with `completionPromptDismissed: true` in its
private `~/.wendy/config.json`, the saved state after declining the optional
post-command shell-completion installer. The operator submits a prompt with Enter and compares a growing assistant reply and the
completed reply with the real provider stream. After the UI returns to Ready,
it types `/quit` and checks normal exit and termios restoration. The scenario
PTY records the isolated terminal output. The observation directory retains
the original terminal bytes, input timeline, three screen snapshots and PCAP.

### Durable agent tasks with local Ollama

Set the same local-chat opt-in and CPU archive, plus `WENDY_E2E_AGENT_SERVICE=true`.
Select `retains a completed task and its request ID across a service restart`
with the serial per-test runner and `--no-managed-agent`. The covered CLI hosts
its own `wendy agent serve` on a kernel-assigned private loopback port. The case
reuses that port and state directory after shutdown. It starts with a fresh
token, no device, no memory and an empty mutation allowlist. Only model traffic
is captured. The command receipts include real exits, task artifacts and the
conflicting replay; the model reply is compared with the completed task output.
The same model and service-unit bounds as local chat apply.

## Test environment

`Scripts/E2ETest.sh` is the preferred runner. It:

- builds the Go CLI into `go/bin` or `WENDY_E2E_CLI_BIN_DIR`
- creates isolated CLI and agent run directories
- puts the managed `wendy` binary first on `PATH`
- passes machine metadata into the Swift tests
- writes xUnit output, command recordings, replay scripts, AI review Markdown,
  and HTML reports

The most useful environment variables are:

| Variable | Purpose |
| --- | --- |
| `WENDY_E2E_RUN_ID` | Explicit run/attempt identifier. |
| `WENDY_E2E_OUTPUT_DIR` | Root directory consumed by `Scripts/E2ETest.sh`. |
| `WENDY_E2E_RUN_DIR` | Run directory consumed by the Swift test harness. |
| `WENDY_E2E_TEST_FILTERS` | Comma-separated test filters. |
| `WENDY_E2E_CLI_RUN_DIR` / `WENDY_E2E_AGENT_RUN_DIR` | Role run directories consumed by scenarios. |
| `WENDY_E2E_CLI_BIN_DIR` | Directory containing the managed `wendy` binary. |
| `WENDY_E2E_CLI_AUTH_CONFIG_PATH` | Dedicated Wendy CLI auth config fixture for authenticated tests. |
| `WENDY_E2E_CLI_ADDRESS` | Optional SSH host for the CLI machine. |
| `WENDY_E2E_AGENT_ADDRESS` | Optional SSH host for the agent/device machine. |
| `WENDY_E2E_DEVICE_ADDRESS` | Device address used by CLI commands while the agent session still runs locally; must not include credentials. |
| `WENDY_E2E_MANAGED_AGENT` | Build and launch a local `wendy-agent` process for the run. macOS managed-agent runs use the real WendyAgentMac app so native file sync and app lifecycle coverage matches production Mac behavior; Linux/WendyOS managed-agent runs continue to use the Go daemon. |
| `WENDY_E2E_CLI_OS` / `WENDY_E2E_AGENT_OS` | Override machine OS metadata. |
| `WENDY_E2E_ISOLATION` | Sandbox mode: `per-test`, `per-run`, or `none`. |
| `WENDY_E2E_PARALLEL` | Enables parallel test execution when supported by the runner. |
| `WENDY_E2E_TEST_TIMEOUT_SECONDS` | SwiftPM test process timeout in seconds; 0 disables. |
| `WENDY_E2E_VERBOSE` | Print every machine command before it runs. |

Sandbox isolation modes:

- `per-test` (default): each test gets separate CLI and agent sandboxes. Use
  this for parallel-safe runs.
- `per-run`: tests share stable role sandboxes for the run. In serial runs, each
  role sandbox is reset before a test's first command.
- `none`: the harness does not override `HOME`, `TMPDIR`, or working directory.
  Existing machine state is used directly.

Authenticated scenarios copy `WENDY_E2E_CLI_AUTH_CONFIG_PATH` into the test
sandbox. Prefer a dedicated E2E fixture config instead of your live
`~/.wendy/config.json`; do not commit fixture configs, and avoid putting
credential-related values directly in shell history. If the variable is not set,
the runner uses the current CLI user's `~/.wendy/config.json` where possible.

For the enrolled-device discovery specs, supply the owned target through
`WENDY_E2E_CLOUD_ENDPOINT`, `WENDY_E2E_CLOUD_TENANT_UUID`, `WENDY_E2E_CLOUD_ASSET_ID`,
`WENDY_E2E_CLOUD_DEVICE_NAME`, `WENDY_E2E_CLOUD_PKI_DEVICE_NAME`, `WENDY_E2E_CLOUD_DEVICE_TYPE`,
`WENDY_E2E_CLOUD_OS` and `WENDY_E2E_CLOUD_CPU_ARCHITECTURE`. Enable
`WENDY_E2E_LAN_READ_ONLY=true` and set `WENDY_E2E_DEVICE_ADDRESS` to the
device’s reserved LAN IP to check discovery and signed-out device info. Enable
`WENDY_E2E_CLOUD_READ_ONLY=true` for authenticated Cloud checks. With both
enabled, the tests also inspect the discovered LAN device using its existing
principal binding. When the Cloud-selected device is reachable on the LAN, set
`WENDY_E2E_CLOUD_LAN_ROUTE` to its expected route (for example
`192.0.2.1:50052`) to validate the notice for whichever route that call uses.
A call that selects LAN does not exercise the broker relay. Use per-test isolation and a single-tenant auth fixture
with a fresh access token, operator certificate and matching device pin.
For either read-only opt-in, pass a dedicated limited file explicitly with
`--cli-auth-config` or `WENDY_E2E_CLI_AUTH_CONFIG_PATH`. A signed-out-only
run may supply an empty JSON object. Exclude refresh and registry credentials
before supplying the file to the runner.

The single disposable Dev enrollment case requires a separately authorized,
isolated Ubuntu ARM64 allocation. Enable `WENDY_E2E_DEV_ENROLLMENT=true` and select
only `wendy device enroll../.enrolls the selected device with Wendy Cloud`.
Use the ordinary covered local CLI + managed Agent, serial per-test isolation,
and an explicit limited `--cli-auth-config`. This opt-in uses the same protected
auth-copy path as the read-only fixtures. Its single Dev context contains fresh
access/certificate/proof-key fields, no refresh/registry authority or secret-store
references, and **empty initial device pins**. Only the original dedicated owner
may refresh/reissue; the test never signs in or maintains a copied session.
Initial admission requires more than35minutes of access/certificate validity.
Subsequent bounded commands require more than1,025seconds: the product's maximum
15-minute certificate-renewal window plus the120-second command and5-second drain
bounds (also exceeding the90-second access-refresh threshold). Copies never refresh.

The case starts its own fresh production Agent using the runner's exact binary
and native capture. It requires genuine `containerd` and `ctr` on PATH and starts
an empty private runtime on a short owned socket before enrollment; reset cleanup
must be able to inspect that runtime. Neither process receives operator credentials.
One unique name and normal CLI-issued UUID bind the actual Cloud row, installed
public leaf and direct authenticated retirement. Revocation is required in the normal CLI result
for that exact leaf; Cloud absence and restarted Open state/key removal are
separate observations. This is not a cryptographic implementation audit.
No existing physical target, arbitrary CA, copied device identity or second
automatic enrollment is allowed. `dev-cloud-enrollment.json` records ownership
before enrollment and retains the exact asset, leaf, command exits and private
Agent/runtime recovery paths as they become known. Nonzero CLI diagnostics are
bounded and checked for credential material before retention. A local pre-dispatch
refusal leaves the one cleanup dispatch available; an actual retirement dispatch
is never repeated. Failed/uncertain retirement keeps private Agent/runtime state
for reconciliation and earns no coverage. Do not retire the outer
allocation or export private inputs while its `cloudMayExist` is true. Operator
copies are removed independently of other cleanup. Local guard controls run with
`python3 -BI Scripts/Fixtures/dev-cloud-enrollment/controls.py` from `swift/`.

For repeated explicit-device inner loops with the Bash runner, add
`--device-cache-fixture /absolute/path/to/e2e-target-cache.json` (or
`WENDY_E2E_CLI_DEVICE_CACHE_FIXTURE`) alongside `--device-address`. The first
run prepares target-only, untrusted `devices.json` address hints after a successful
`device info --read-only` preflight in a temporary HOME. The supplied auth fixture
must already contain a saved device principal for the explicit target hostname.
The CLI parses and enforces that existing binding on every connection; cache
metadata never creates or replaces identity bindings. In particular, a cached
`mtls: true` value is a routing hint, not proof of an authenticated connection.
Unset `WENDY_AGENT_SOCKET`: the runner, preflight and opted-in scenario reject
this ambient override because it bypasses the explicit device address.
Preparation pays the normal cold lookup cost. Later runs seed that preflight
HOME from the prepared fixture and check reachability using the real CLI and
its mandatory saved binding. Each run writes a separate refreshed snapshot;
tests copy it into their own HOME. No TLS session cache, pin store or additional
credentials are copied.
The preflight command has a separate 30-second deadline; `--test-timeout` applies
to the subsequent Swift test process.

Only scenario calls with `run(useDeviceCache: true)` consume that snapshot;
currently the explicit-device and non-interactive device-info specs opt in.
Discovery and other scenarios remain cold by default. This requires `per-test`
isolation and an unmanaged explicit target. The prepared fixture is immutable
and bound to the exact target argument. Use a named LAN target that the CLI
persists in its discovery cache; IP literals do not produce these entries.
Missing fixtures are prepared; malformed or mismatched fixtures fail setup.
The CLI retains its normal stale-address
fallback. Remove a stale fixture to prepare a fresh one rather than repeatedly
paying for fallback. Use a dedicated path, never your personal
`~/.wendy/devices.json`. Do not commit fixture files. The PowerShell runner does
not prepare these fixtures.

## Artifacts

The E2E workflow uses two artifact layouts: attempt directories from individual
test runs, and aggregate run directories that keep attempt-level artifacts
separate from per-test observations.

### Attempt directory

`Scripts/E2ETest.sh` writes one attempt directory under the output directory.
Attempt-level artifacts stay at the attempt root. Per-test observation
directories use the test file stem without the `Tests` suffix, dasherized; test
directories use the dasherized test name.

```text
<output-dir>/<attempt-id>/
├── attempt.json
├── test-results.xml
├── test-results.raw.xml          # only when XML sanitization changed the file
└── observations/
    └── <suite>/<test>/
        ├── recording.md
        ├── recording.sh.txt
        └── test.json
```

The runner also saves `known-issues.json`, a compact projection of native Swift
Testing ABI v0 issue events. The adapter reads `issue.isKnown` directly. Swift
6.3.2 serializes the issue kind in the primary event diagnostic. A failing
diagnostic whose primary text equals `Known issue was not recorded` identifies
an unexpected pass. User comments are separate diagnostics.

The artifact counts known assertions and unexpected passes for each
test and parameter case, separately for every attempt. The overview and HTML
report distinguish tests with known issues from clean passes. Unexpected passes
fail the test, including across retries. An independent failure in the same test
keeps its failure status. Older xUnit-only attempts retain their original
classification. With coverage enabled, use `passingOnlyEligible` in new
`coverage/tests.json` records when selecting evidence from clean passes.

The attempt ID has the shape:

```text
<workflow-name>.<run-id>.<target-name>.<attempt-number>
```

For example:

```text
swift-e2e-tests.local0000.macos-15-to-wendyos-raspberry-pi-5.0001
```

### Aggregate run directory

`make e2e-aggregate` or `Scripts/E2EAggregate.sh` maps one or more attempt
directories into a run directory:

```text
<output-dir>/<workflow-name>.<run-id>/
├── attempts/
│   └── <target-name>/<attempt-number>/
│       ├── attempt.json
│       ├── test-results.xml
│       └── test-results.raw.xml  # only when present in the source attempt
├── source-index.md
└── observations/
    └── <suite>/<test>/
        ├── source.md
        ├── test.json
        └── <target-name>/<attempt-number>/
            ├── recording.md
            ├── recording.sh.txt
            └── test.json
```

The `attempts/` tree keeps every attempt-root artifact except `observations/`,
so preflight logs and metadata remain attached to the attempt. Aggregate runs
also copy `test.json` to the test root and write `source.md`, which contains the
extracted test source range including the DocC/spec comment above `@Test` when
present. `source-index.md` lists those source artifacts for AI and human review.

`make e2e-review` runs a single AI review pass and writes run-level issue files
into the aggregate run directory:

```text
<run>/review.<reviewer>/<slug>.md
```

`make e2e-report` writes the rendered report files at the aggregate run root:

```text
<run>/index.html
<run>/review.md
<run>/review.html
```

`recording.md` is the human-readable command log. `recording.sh.txt` replays the
captured `sh()` calls in order for manual debugging. `source.md` is kept
separate from recordings so runtime transcripts stay focused while review still
has the spec/test source that produced them.

AI review files are Markdown. Top-level `review.md` is the compact aggregate
that can be posted as a CI comment. Attempt, overview, and AI review JSON
schemas live in `Support/Schemas/`. The coverage schema describes the source manifest, captured test records, and attempt and aggregate summaries. The diff and test schemas describe the saved comparison and observation metadata.

### Reference directory

`make e2e-reference` renders static reference documentation from the suite and
test documentation comments, independent of any test run. It writes local files
and opens `index.html`; it does not start a web server or network listener.

```text
Build/Reference/
├── index.html
└── <suite>.html
```

Use this artifact to review the behavioral reference generated from the current
E2E source files.

`swift-e2e-testing reference --spec-review` (or `--include-disabled-state`)
adds static availability metadata in HTML, Markdown and JSON. `enabled` means
no recognized availability trait restricts the declaration; it does not mean the
test passed or its runtime prerequisites are satisfied. Unconditional `.disabled`
is `disabled`. `.enabled(if:)`, conditional `.disabled` and
closure conditions are `conditional`: the generator never evaluates Swift
expressions, even literal booleans. Suite traits are inherited. An unconditional
disable takes precedence over conditional traits. Trait source is retained as
`availabilityReason`, including any literal explanation, without evaluating
interpolation or computed reasons. Predicate overloads, including a reason followed
by a closure or predicate expression, remain conditional. Ordinary reference output
still omits metadata. Generic argument lists inside traits are not parsed:
commas in an expression such as `.disabled(Reason<Int, String>.comment)` can be
reported conservatively as `conditional` (unknown), even when Swift resolves the
expression to an unconditional comment. A parenthesized generic expression is
supported because its commas are grouped. Other supported computed comments remain
unconditional; the extractor does not typecheck or evaluate their expressions.

For API consumers, `Entry.availability` and `Entry.availabilityReason` are additive.
The existing `isDisabled` initializer/property remains available; false alone is
not evidence of enablement. Setting that property explicitly resets availability
and clears its reason. JSON with availability metadata adds `availability` and
`availabilityReason` (when present). It retains `isDisabled` for static enabled or
disabled entries, and omits that legacy boolean for conditional entries so they
cannot be mistaken for enabled. Consumers requiring that key must migrate to
`availability` before reading conditional entries.

The extractor follows the repository convention: standalone `@Suite` / `@Test`
attributes followed by backticked `struct` / `func` names, one flattened suite per
command file. Its small lexical scanner balances function bodies and attributes
across ordinary, raw and multiline strings (including interpolation), quoted
identifiers, line comments and nested block comments. It also handles a function's
opening brace on a later line. This is not a complete Swift parser: regex literals,
inline attribute/declaration layouts, custom or qualified availability traits,
nested suite inheritance and conditional compilation are not interpreted. Keep
availability traits directly in the suite/test attribute when using this reference.

Recognized unterminated `@Test` / `@Suite` attributes fail file/directory parsing
and the CLI with a source path and line diagnostic. CLI directory output validates
all sources before writing any files. The existing nonthrowing `parseSource` API
returns no documents for this error, rather than a partial reference; use the
throwing `parseFile` API when diagnostics are needed. Other Swift syntax errors
are outside this bounded validation.

## Writing tests

### Organization and naming

Use one flattened suite per command area, and keep exactly one `@Suite` per
source file. The suite name is the command phrase; the test name completes the
behavior sentence. Put related aliases or deprecated command areas in their own
test files rather than adding a second suite to an existing file. Inside
backticked Swift suite or test identifiers, wrap command fragments, aliases, and
flags that should render as code with single quotes. The reference extractor
converts those quoted spans to Markdown code spans (and HTML `<code>` elements).
Use `'... subcommand'` when referring to a related command under the same suite
prefix.

When the same behavior is specified for multiple related commands, keep the same
suite structure, section order, and test-name wording wherever possible. Change
only the quoted command fragment or the smallest phrase needed to distinguish the
command path.

```swift
// WendyDeviceInfoTests.swift
@Suite
struct `'wendy device info'` {
    @Test
    func `prints JSON device information`() async throws {
        // Test body.
    }

    @Test
    func `'--json' reports a missing device without prompting`() async throws {
        // Test body.
    }
}

// WendyDevicePsTests.swift
@Suite
struct `'wendy device ps'` {
    @Test
    func `aliases '... device apps list'`() async throws {
        // Test body.
    }
}
```

This renders as:

```text
wendy device info prints JSON device information
```

Name test files exactly as the suite inside them using PascalCase plus
`Tests.swift`:

```text
WendyDeviceInfoTests.swift
WendyAnalyticsStatusTests.swift
WendyJsonValidateTests.swift
```

Keep command-mode flags in the test name when they belong to the same command:

```swift
@Suite
struct `'wendy info'` {
    @Test
    func `prints CLI and system details`() async throws {}

    @Test
    func `'--json' prints CLI and system details as JSON`() async throws {}
}
```

Use a separate suite only when the variant reads better as its own command, such
as `wendy --version`.

### Scenarios

Write E2E actions, fixture orchestration and behavioral assertions in Swift. Use
the scenario’s sessions and its existing before/after hooks so commands, cleanup
and observations belong to the same test. Drive the real product binaries; put
a missing shared capability in the harness when a concrete scenario requires it.
Sample applications and inputs may use the language whose behavior is under test.

Use scenarios for setup and teardown. Do not start E2E sessions in suite `init`
or `deinit`; the harness needs the `@Test` call site to choose the right sandbox
and recording paths.

```swift
@Suite
struct `'wendy device info'` {
    let scenario = CLIAndAgentScenario()

    @Test
    func `prints JSON device information`() async throws {
        try await self.scenario.run { cli, agent in
            let agentAddress = agent.machine.address

            try await cli.sh("wendy --json --device \(agentAddress) device info") { result in
                #expect(result.status.isSuccess)
                #expect(result.stderr.isEmpty)
            }
        }
    }
}
```

`CLIAndAgentScenario` creates CLI and agent sessions, attaches the recorder,
installs the managed CLI on `PATH`, configures isolated `HOME` and `TMPDIR`, and
copies the auth fixture for authenticated tests. For scenario-specific target
setup or cleanup, pass `before` and/or `after` hooks to the scenario initializer;
`after` runs even when setup or the test body fails, and the original failure is
preserved unless cleanup is the only failure.

```swift
let scenario = CLIAndAgentScenario(
    before: { _, agent in
        try await agent.sh("brew uninstall --force hello || true")
    },
    after: { _, agent in
        try await agent.sh("brew uninstall --force hello || true")
    }
)
```

### Protected OTA fixture

The two PR-image update specs require a disposable Linux CLI host and a rebootable WendyOS A/B guest. Set `WENDY_E2E_OTA_FIXTURE` to the absolute path of the fixture driver on the CLI host. The fixture is currently unavailable. The driver accepts `prepare PROFILE DIRECTORY` and `release DIRECTORY`. Preparation creates a fresh disk overlay, NVRAM, identity and private trust per scenario. Release must clean up even after partial preparation.

The directory supplies the explicit CLI selector (`device`), Builder model (`device-type`), private SSH configuration for host alias `target`, named `ssh_config`, and a fixture-only HTTPS proxy (`https-proxy`) and CA (`ca.pem`). The route serves pinned GCS PR manifests, releases and guest-reachable OTA bytes with external egress blocked. The guest identity and SSH host key survive its reboot. Both profiles start on a different build with no pending update or previous health receipt.

- `pr-build` serves PR 42 with manifest version `latest` and an image stamped `pr-42`.
- `mismatched-build` serves PR 42 with manifest version `pr-42` and an image stamped `pr-41`. Supply the real target-architecture `requested-agent` and the bare SHA-256 of the image-bundled Agent in `bundled-agent.sha256`. Use an install mode where the image replaces the Agent and no persistent supervisor override retains the uploaded binary.

The specs invoke `wendy` with a 14-minute deadline, reconnect independently over SSH, and inspect boot ID, slot, build and the new committed receipt. The binary case hashes the running process through `/proc/<pid>/exe`.

### Specification prose

Add a Markdown-capable `/** ... */` block immediately before each `@Test`. Write
it as concise product documentation for the behavior under test.

```swift
/**
 Prints the top-level help shown to users who ask for command discovery.

 The output explains what Wendy is, groups related commands, shows global flags,
 and emits no stderr diagnostics because help is a successful informational
 command.
 */
@Test
func `prints top-level help`() async throws {
    // Assertions go here.
}
```

Use the test body for precise requirements: exit status, stdout/stderr, JSON
shape, filesystem changes, config mutations, and failure behavior.

### Assertions

Prefer direct, useful assertions while a pattern is new:

```swift
#expect(result.status.isSuccess)
#expect(result.stderr.isEmpty)
#expect(result.stdout.contains("Project Commands:"))
```

Check which resource produced the observation, for example by reading the app ID
inside the running app. For a filtered result, require every expected row and
reject any row outside the filter. When a command should fail, verify that the
child exited normally before checking its error. A timeout, signal, or test
harness error must fail the test.

When a pattern repeats, move it into a named helper so test bodies read like
executable requirements.

### Known defects

Run every implemented defect spec whenever its real prerequisites are available.
Wrap the smallest expected failing assertion in Swift Testing's strict
`withKnownIssue("[WDY-ID — title](full issue URL)")`. For a confirmed defect
without a ticket, describe the specific behavior in the comment. Keep the
intended result, setup, CLI invocation, independent checks, timeouts and cleanup
outside the marker except for that assertion. If the behavior is fixed, Swift
Testing fails the test until the marker is removed. A missing fixture belongs in
an availability trait with its own reason.

### Disabled specs

Use disabled tests for agreed behavior that has not been implemented yet:

```swift
/**
 Creates a minimal Swift WendyOS project in an empty directory.

 The command accepts app id, target, language, entitlements, and git choices,
 then writes the expected project files and concise success guidance.
 */
@Test(.disabled("SPEC STUB: behavior agreed, implementation pending"))
func `creates a minimal Swift WendyOS project non-interactively`() async throws {
    // TODO: implement.
}
```

A good disabled spec names one user-visible behavior and captures the important
setup, action, output, and side effects.

## Session API reference

`WendyE2EMachine` describes a command target: `id`, `name`, `os`, tags,
`isLocal`, optional SSH user, and resolved address. Known machines are:

```swift
WendyE2EMachine.current
WendyE2EMachine.cli
WendyE2EMachine.agent
```

`WENDY_E2E_CLI_OS` and `WENDY_E2E_AGENT_OS` override the known machines' OS
metadata. Supported values are macOS, Linux, Windows, and WendyOS.

`WendyE2ESession` runs commands on a machine:

```swift
let cli = try await WendyE2ESession.begin(for: WendyE2EMachine.cli)
try await cli.sh("wendy --version")
try await cli.end()
```

For a bounded foreground command on a **local POSIX session**, pass literal argv:

```swift
let result = try await cli.run(executable: "wendy", arguments: ["--version"], timeoutSeconds: 20)
try result.requireSuccess()
```

The child inherits the session environment and working directory. Supply
`environment:` for an exact replacement, including any required PATH and coverage
location. Ordinary commands and streams use the existing redacted recorder.
For credential-bearing commands pass `recording: .privateCommand`; only execution
metadata is recorded. Keep sensitive values out of assertion diagnostics.

SwiftPM builds the sibling `wendy-e2e-process` tool with the package. Its dedicated
process group is owned through command completion, timeout or task cancellation.
The foreground child has closed input. On normal exit the harness drains any
remaining members of that group and returns the leader’s status. A deadline
returns 124, sets `timedOut` and preserves partial stdout and stderr. Cancellation
throws after cleanup. Under the stock suite watchdog, each supervisor also
registers before spawning so it can drain its group on the outer suite deadline.
SSH and Windows sessions are rejected before launch.

Use `WendyE2ESession.with` for cleanup-safe lifetimes:

```swift
try await WendyE2ESession.with(
    WendyE2EMachine.cli,
    WendyE2EMachine.agent
) { cli, agent in
    try await cli.sh("wendy --version")
    try await agent.sh("nc -z 127.0.0.1 50051")
}
```

The single-string forms of `sh` and `pty` use the same command text for POSIX
shells and PowerShell. Use them only when the command is portable across the
machines under test.

The no-callback forms of `sh` and `pty` require the command to succeed. Use the
callback form when a command may fail or needs assertions:

```swift
try await cli.sh("wendy --json device info") { result in
    #expect(result.status.isSuccess)
    #expect(result.stderr.isEmpty)
}
```

Use `pty` for commands whose behavior depends on having an interactive terminal:

```swift
try await cli.pty("wendy device info") { result in
    #expect(result.status.isSuccess)
}
```

For OS-specific shell syntax, provide both variants. The session chooses `posix`
for macOS, Linux, and WendyOS machines, and `power` for Windows machines:

```swift
try await agent.sh(
    posix: "nc -z 127.0.0.1 50051",
    power: "Test-NetConnection -ComputerName 127.0.0.1 -Port 50051"
)
```

The variant form also supports callbacks:

```swift
try await cli.sh(
    posix: "printf 'hello\\n'",
    power: "Write-Output hello"
) { result in
    #expect(result.normalizedStdout == "hello")
}
```

`WendyE2ESession.wendyCacheDirectory` returns the Wendy cache path for the
session's machine OS and environment.

Sessions run locally when the machine is local. If a machine is created or
configured with an address, commands run over SSH and include the configured
user when present.

## Direct test invocation

When bypassing `Scripts/E2ETest.sh`, set the same environment the wrapper would
normally provide:

```bash
RUN_ID="current"
RUN_DIR="$PWD/.build/e2e/$RUN_ID"
CLI_RUN_DIR="$HOME/.wendy/e2e/$RUN_ID/cli"
CLI_BIN_DIR="$PWD/../../go/bin"
# Use a dedicated E2E auth fixture, not your live ~/.wendy/config.json.
CLI_AUTH_CONFIG_PATH="$HOME/.wendy/e2e-config.json"
AGENT_RUN_DIR="$HOME/.wendy/e2e/$RUN_ID/agent"

rm -rf "$RUN_DIR" "$CLI_RUN_DIR" "$AGENT_RUN_DIR"
mkdir -p "$CLI_BIN_DIR"
(cd ../../go && go build -o "$CLI_BIN_DIR/wendy" ./cmd/wendy)

WENDY_E2E_RUN_ID="$RUN_ID" \
WENDY_E2E_RUN_DIR="$RUN_DIR" \
WENDY_E2E_CLI_RUN_DIR="$CLI_RUN_DIR" \
WENDY_E2E_CLI_BIN_DIR="$CLI_BIN_DIR" \
WENDY_E2E_CLI_AUTH_CONFIG_PATH="$CLI_AUTH_CONFIG_PATH" \
WENDY_E2E_AGENT_RUN_DIR="$AGENT_RUN_DIR" \
WENDY_E2E_ISOLATION=per-run \
swift test --filter WendyE2ETests
```

Prefer the wrapper for normal development; use this only when debugging the
harness itself. Authenticated tests copy `CLI_AUTH_CONFIG_PATH` into sandbox
directories, so keep the fixture out of version control and remove stale
sandboxes when they are no longer needed.

The CPU detection campaign uses `WENDY_E2E_INFERENCE_CAMPAIGN=1` in the
reserved Linux camera fixture. Select `records detections and preserves peer capture
across disarm and rearm` with a serial per-test
managed Agent at `127.0.0.1:50051`. The private qualification packet provides
the Agent's locked ARM64 dependencies, pinned DETR weights and two annotated
COCO photographs. The scenario downloads the triggered episodes after removing
the detector. It checks decoded pictures, person boxes, scored absence and
cooldown, and records a separate camera episode while the detector is disarmed.

The positive photograph is “Han” by Nick J Webb (COCO val2017 image 785,
person annotation 442619). The fixture resizes the full photograph to 320×240
and converts it to limited-range YUYV422. [Original photograph](https://www.flickr.com/photos/nickwebb/6795644157/) · [CC BY 2.0](https://creativecommons.org/licenses/by/2.0/)

## Auth Modes acceptance

Run the local and isolated tiers through the normal entry point (no board,
Cloud login, shared CLI config or running Agent is needed):

```bash
bash Scripts/E2ETest.sh --no-managed-agent --test-timeout 1200 \
  --filter 'wendy auth local-key show' --filter 'Auth Modes isolated acceptance'
```

The CLI subprocesses use separate config directories. The Swift scenario and
recorder capture Go's structured test events, actual CLI commands and diagnostics,
plus every method/caller admission decision. Missing selections, skips inside
an enabled isolated test, build/setup failures and unexpected failures are red.
Remote CLI and Windows tiers are explicitly skipped. Isolated Go compilation
uses a checkout-owned cache under `Build/auth-modes-go-cache`; `GOMODCACHE`
may select an existing module cache.

The production Agent lifecycle is separately opt-in on a **disposable Ubuntu
guest**. A local binary and an isolated HOME alone do not isolate host services:

```bash
WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT=true \
  bash Scripts/E2ETest.sh --managed-agent \
  --filter 'Auth Modes production Agent journey'
```

With the current main runner, add `--coverage` for native Go counters. The
scenario runs the same production Agent binary with private config, telemetry
and data directories and loopback ports, with `network-access=local`, host
admin/sensor sockets disabled, kernel log collection disabled and a private
unused containerd address. That supported policy limits listeners, discovery
and USB interface maintenance; it does not isolate outbound traffic. The Agent
still performs its ordinary Roughtime requests. The journey
checks real Open/Closed transitions, role management, viewer log replay, keyless
restarts and Open restoration. A mistyped teammate public-export path must report
the exact local-file error without changing sorted inventory; retrying its valid
export must grant the intended role. Every fixture Agent must exit normally and,
when instrumented, provide native counters matching the runner binary's hash.
`auth-modes-agent-processes.json`, per-process logs and a cleanup receipt record
those separate Agent participants and removal of the temporary keys/state;
the runner's managed Agent keeps its original reset/export PID. Go fixture unit
coverage never contributes. The A28 non-flash storage-validation spec runs in
the ordinary isolated tier and does not start an Agent.

The optional registry case additionally requires
`WENDY_E2E_AUTH_MODES_REGISTRY=true` and
`WENDY_E2E_AUTH_MODES_REGISTRY_FIXTURE=/private/registry-fixture.json`:

```json
{
  "disposable": true,
  "containerdAddress": "/run/e2e-target-store/containerd.sock",
  "ctrBinary": "/opt/e2e/bin/ctr",
  "dockerBinDirectory": "/opt/e2e/docker/bin",
  "dockerConfigDirectory": "/private/e2e-docker-config",
  "dockerHost": "unix:///run/e2e-builder/docker.sock"
}
```

Provision the private builder and target store outside the test; no test uses
sudo or a host runtime. The requested fixture must exist and Docker config must
contain no registry credentials. Missing prerequisites fail an opted-in local
run. Registry port `127.0.0.1:5000` must be free, and the fixture verifies its
production Agent owns that listener before deploying. Normal `wendy run
--chunking off --builder docker --deploy` builds tiny `FROM scratch` images:
owner deploys v1, an added operator updates to v2, and both remain stopped.
Independent OCI exports from the owned backend verify each manifest digest and
marker payload, rather than relying only on version labels. Exact app removal
and cleanup preserve pre-existing image refs. The owner then enables keyless;
a fresh signed-out computer deploys a distinct stopped app with verified image
bytes, leaving the control image and trusted list unchanged. Owner cleanup and
switching keyless off precede Open restoration. The provisioner owns builder/store
shutdown. Per-test artifact paths prevent receipt collisions even with per-run
CLI isolation; no registry crypto client or custom proxy is introduced.

`WENDY_E2E_AUTH_MODES_APP_LIFECYCLE=true` extends that same registry fixture
with ordinary operator start/stop/restart for both registry image versions. It checks
independent loopback HTTP marker bytes and fresh instance tokens, actual backend
tasks and inventory state, and viewer refusals that leave the workload serving.
The operator also uses public app attach to read the image’s exact marker via
its harmless `/app --marker` command; viewer attach is refused. A third version
uses normal `wendy run --chunking force --no-restart` and that one-shot marker
command, proving chunked delivery, actual output, stopped state and independently
exported replacement bytes/digest. The base registry tier remains stopped-only.
This requires containerd's standard client FIFO directory `/run/containerd/fifo`
to be provisioned for the ordinary Agent user in the disposable guest. The
registry/chunk tier also needs an externally owned, writable private
`/var/lib/wendy` tmpfs: forced chunking uses `/var/lib/wendy/chunk-staging` and
`/var/lib/wendy/chunk-index.db`. This prerequisite applies to chunk delivery as
well as the namespace tier’s local socket paths. The provisioner owns this
mount and its teardown. The test adds no sudo and never uses a host runtime. Cleanup stops/reaps only exact owned
tasks and apps, including failed starts.

`WENDY_E2E_AUTH_MODES_SEED=true` enables A30 against an externally provisioned,
empty, writable guest `/config` (a small tmpfs suffices). The production Agent
first retains an unusable truncated seed without installing or consuming it,
and continues protectively Closed on the same PID. Its valid owner handoff then
recovers ownership, writes 0600 state/hash, and preserves ordinary role
changes across cold starts and retains Open after a repeated consumed handoff.
This is separate from the three deferred assisted USB cases and writes no disk.
A29 uses only its own private store and valid backup: truncation occurs while the
Agent is stopped. Truncated, group-writable and incompatible saved-role fixtures
retain their exact bytes/modes while the same live PID refuses them protectively.
The valid backup restores the original roles and owner Open transition.

WDY-4446's explicit desktop-alias early-refusal assertion runs by default. Only
the exact alias-not-found route after an otherwise successful manifest lookup is
a known issue through unconditional strict `withKnownIssue`; a fixed result is an
unexpected pass. Mixed alias outcomes, catalog warnings, setup/tool errors and
changed identity stay red.
Agent-only Linux Desktop/Unitree installation previews remain no-write checks.

An additional `WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE=/private/namespaces.json`
opts into pre-provisioned Agent/client network namespaces outside the runner
namespace, both executing as the ordinary guest user with no default route.
The JSON declares `disposable: true`, `agentPrefix` and `clientPrefix` argument
arrays for external exec launchers, `agentIP`, and `publisherPythonPath` for the
publishing fixture only. Private Agent runtime views must provide its admin and
sensor socket directories and `/run/wendy-agent`; no existing nodes or PID
markers may be present. The test verifies actual descendant Agent executable,
UID and native counter PID even when a launcher has a monitor. Local UDS status
must report operator and leave the LAN marker unchanged; authenticated viewer
info/logs must record the actual Agent PID. The fixture installs the packaged Avahi service only if absent, then checks
the real Agent-authored access/TLS/port (and Enrolled principal) XML. The private
publisher uses those values with a declared instance/display name. Public CLI
fresh-computer PTY discovery must show the name, address and ◐ in one row and
the literal `◐ closed (trusted keys only)` legend; ordinary pipe JSON independently
checks target identity/access. The owner trusts the fresh browser as viewer
before its first scan. The same viewer then re-discovers unchanged Closed state.
Only WDY-4450’s exact successful-command/missing-marker result is known through
unconditional strict `withKnownIssue`; a fixed result is an unexpected pass.
Setup, transport, cleanup and mixed or different functional failures stay red.
Publisher cleanup bounds shutdown, reaps launchers and verifies no
process-group members remain, with its own cleanup receipt. There is no Avahi daemon
or physical advertising claim. Only the owned template is removed in cleanup.

The namespace tier also exercises offline Enrolled startup using the existing
first-party `deliverypki` utility. An uninstrumented setup-only Go test creates
fresh isolated-tenant credentials and private files via a temporary overlay;
it supplies no coverage or behavioral assertions. Production CLI/Agent processes
verify Enrolled reporting and six Cloud-managed refusals without changing
persisted enrollment or dormant keys. The exact first-contact notice and saved
tenant/device binding, SPKI fingerprint and expiry are checked independently.
A fresh local-key-only computer must receive organization sign-in guidance,
while the tenant operator still reads ordinary info using the same binding. An
offline truncated dormant store must retain live Enrolled behavior and enrollment
bytes; restoring its own valid backup preserves the original dormant keys.
No real account, live Cloud issuance, Cloud authorization substitute or live unenrollment is involved. Namespace tests
are explicit skips without their fixture; opted-in missing prerequisites fail.

`WENDY_E2E_AUTH_MODES_INTERACTIVE=true` adds bounded PTY desktop selection and
owner Yes consent. Navigation waits for the selected desktop row before Enter.
Linux instructions must include `--network-access network`; Mac instructions
must describe first-launch network consent. Both selected-machine headings and
both actionable `--close` refusals are checked without running the printed command.
`WENDY_E2E_AUTH_MODES_INSTALLER_CATALOG=true` additionally checks the ordinary
Pi drive `--close` refusal against an absent private path; it requires the catalog,
but never writes a destination or runs a physical first-boot route.

The optional `WENDY_E2E_AUTH_MODES_LEGACY_FIXTURE=/private/legacy.json` schema is
`{"disposable":true,"binary":"/absolute/pre-feature/wendy-agent","sha256":"expected hash"}`.
It verifies ordinary read-only info and actionable unsupported access/key-list
refusals using the current CLI. The separate old Agent is uninstrumented and
never contributes coverage; its process/cleanup receipt is separate from the
current Agent participants. The old binary contributes no counters; the current
CLI and the normal managed Agent’s regular capture interval remain eligible.
The existing setup-only Go overlay also generates two public unsupported-profile
inputs for A10; production CLI/Agent refusals must preserve the trusted state.

`WENDY_E2E_AUTH_MODES_SUDO_FIXTURE=/private/sudo-identity.json` enables A01
on an externally provisioned private mount/network namespace. Its JSON contains
`disposable: true`, `ordinaryPrefix`, `elevatedPrefix`, `invokingHome`, `rootHome`,
`privateUserSource` and `privateRootSource`. Both actual account homes must be
blank private tmpfs mounts with those source labels, with only loopback present.
The elevated prefix must use real `sudo -n -H`, preserving `GOCOVERDIR`; no
`WENDY_CONFIG_DIR` override is used. Source/coverage paths must remain accessible.
Before ordinary creation, sudo show and non-flash installer entry points must
refuse to create a key. After creation, sudo must preserve the exact identity,
owner UID and 0600 mode and announce its fingerprint before unsupported-storage
refusal. Only observed, exact test-created identity/config artifacts are deleted;
the external provisioner owns namespace teardown. Public CLI counters and a
separate cleanup receipt are retained, with no private key bytes in recordings.
Each elevated invocation uses a fresh private `GOCOVERDIR` and a before/after
native-file manifest: one invocation PID must match its counters. Only its new
regular receipt/counter/metadata files are handed back to the ordinary UID and
imported into the normal scenario directory. Existing covmeta is deduplicated
only after identical bytes/hash, preserving its owner. The ordinary UID must
read/hash imported files before the runner’s unmodified aggregate/archive. An
invocation that exits without counters retains its matched readable receipt and
fails. Identity files never participate in this handoff.
A29 also checks specific persistence errors in its own read-only config directory,
restores permissions in `finally`, and verifies normal keyless/reopen retries.

[AuthModesCoverage.json](AuthModesCoverage.json) maps all 31 approved scenarios to
implemented assertions and explicitly unfinished/external sub-assertions. It is
not a results file. The 207-row frozen matrix is independent of the runtime
permission table. Its 1,242 decisions prove admission to inert handlers, and
12 registered unmapped unary/stream calls prove refusal before entry. Neither
establishes physical operations. This PR's local run exercises no hardware method
rows. Every matrix row remains hardware-unverified by that run, even if its
isolated admission succeeds. Live CLI recordings establish the specific commands
and effects observed; they do not claim wire attribution for all 207 rows.

[WDY-4393 — Owner CLI can keep treating a reopened device as Closed after polling
during restart](https://linear.app/wendylabsinc/issue/WDY-4393/owner-cli-can-keep-treating-a-reopened-device-as-closed-after-polling)
runs as an ordinary positive regression on supported local platforms after
[WendyOS #3165 — Fix Closed-device reopening and redirected key imports](https://github.com/wendylabsinc/WendyOS/pull/3165)
fixed polling during restart. It has no known-issue scope.
The normal-entry enrollment test protects the fix in
[WendyOS #3071 — feat(cli): use, manage and install Closed devices](https://github.com/wendylabsinc/WendyOS/pull/3071)
for [WDY-4392 — CLI refuses to enroll a Closed device with its verified owner key](https://linear.app/wendylabsinc/issue/WDY-4392/cli-refuses-to-enroll-a-closed-device-with-its-verified-owner-key).
Its isolated Cloud intentionally denies enrollment authority after local ownership
passes. It never labels a partial synthetic enrollment as success.

Physical suites are nested under one serialized `AuthModesLiveAcceptance` parent;
setup, both saved-keyless Cloud cases and recovery cannot overlap within one Swift
Testing process. Set `WENDY_E2E_AUTH_MODES_LIVE=true`, select the exact
`--device-address`, and provide `WENDY_E2E_AUTH_MODES_TARGET` pointing to a private
JSON file with these fields:

```json
{
  "device": "dedicated-board.local",
  "resource": "ci-owned-board",
  "holder": "the exact reservation holder",
  "recoveryDirectory": "/private/tmp/auth-modes-dedicated-run",
  "cloudGRPC": "api.dev.example:443",
  "tenant": "the-disposable-tenant-uuid",
  "mdnsInstance": "dedicated-board",
  "disposableEnrollment": true
}
```

`RANCH_ORGANIZATION_ROOT/reservations/<resource>` must already contain that exact
holder and a future ISO8601 `until` time. The suite never creates/releases a
reservation. The runner owns that booking through final cleanup and must not run
another process against the same target concurrently. A fresh device journey
requires an independently observed Open baseline. Reconcile a prior journal
under the same booking before preparing new keys; recovery failure retains the
journal and credentials and fails the test. No fault injection, privileged shell,
updater, recovery boot or automated flash is performed.

`WENDY_E2E_AUTH_MODES_DISCOVERY=true` enables target-only TXT observations on
macOS with `dns-sd`. Provide `mdnsInstance` for this exact board and use its
`.local` hostname as the explicit device. The observer resolves only that named
`_wendyos._udp` instance, checks the returned hostname and expected `access` TXT,
and terminates every DNS-SD process. It never browses or probes other boards.
The device case observes Open/Closed; with the Cloud opt-in, the corresponding
case also observes Enrolled and returned Closed. Unsupported discovery platforms
are skipped. The coverage map separates implemented-but-unrun live assertions
from sub-assertions with no executable check.

Device cases use the existing immutable prebuilt HTTP fixture, separate owner,
recovery-owner, operator, viewer and stranger keys, independent HTTP observations
and exact app cleanup. Keyless transitions use a bounded read-only app readiness barrier beyond the
Agent's scheduled restart budget. Only classified transient transport failures
may retry; mutations and authorization/setup failures are never retried.
The prebuilt Compose journey does not claim physical
registry image-push coverage. `WENDY_E2E_AUTH_MODES_REBOOT=true` additionally opts
into the normal operator reboot test. It reads only
`/proc/sys/kernel/random/boot_id` through the authorized owner's normal
`device shell -- cat` command on the selected target, requiring two valid,
different boot UUIDs. No second SSH login is needed.

Cloud adds `WENDY_E2E_AUTH_MODES_CLOUD=true` and the runner's dedicated
`--cli-auth-config /private/path/auth.json`. Exactly one operator context must
match the configured TLS endpoint and tenant. The scenario copies that fixture
under runner isolation; no ambient login is used. The recovery directory holds
only the test's generated keys and copied dedicated session until restoration.
Each enrollment uses a fresh name and records its returned UUID; no legacy asset
ID is required. Before deletion, the public read-only
`device unenroll --check --asset-id <exact UUID>` independently verifies the
installed device principal, leaf, tenant, endpoint, Cloud binding and guarded
reset capability. Cleanup refuses a changed UUID, never deletes by name alone,
and uses the normal Cloud-owned signed removal path. Secret config values and
private keys are never printed. Run with the same runner entry point and filter
`AuthModesLiveAcceptance`; Cloud and reboot cases remain skipped unless their
additional switches are set.

The three USB first-boot cases remain **assisted and deferred** pending discussion
with the E2E area lane. Their external-provisioning interface is retained for a
future authorized assisted run. Select exactly one
`WENDY_E2E_AUTH_MODES_USB_ROUTE` (`orin`, `thor`, `dragonwing`), provide
`--agent-address` for that board, and set `WENDY_E2E_AUTH_MODES_USB_RECEIPT` to a
private JSON receipt with `route`, `device`, `imageSHA256`,
`installerExitStatus`, `firstBootID`, `fingerprint`,
`installerConfigDirectory` and the actual remote `accessFile` path. A person or
separately authorized provisioner performs `install --close`; these tests only
verify the resulting first boot, seeded owner, file mode and second-key refusal.
Unselected routes are skipped. The receipt is evidence of external provisioning,
not proof that this suite performed a flash or proved post-install reboot
persistence. Outstanding assertions remain listed in the coverage map.
