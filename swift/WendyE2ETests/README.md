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
and the BuildKit digest in `Tests/WendyE2ETests/StagefileLLBFixture.swift`.
Select only `builds and rebuilds a locked Stagefile through direct LLB`.
It builds a standalone copy, checks the loaded ARM64 image and exact source,
serves its real HTTP API, edits/rebuilds, and checks the new payload while the
first image and an independent sentinel keep serving. Stagefile, lock and manifest stay
unchanged; teardown removes only its containers, tags, builder and volume.
Container HTTP probes use loopback inside `--network none`; no host ports,
auth or target Agent are required. A managed instrumented Agent may still be
started by the normal runner to retain the canonical coverage scope.
Without the opt-in or on another platform these specs skip before setup.
From `swift/`, run the offline fixture controls with
`swift test --package-path WendyE2ETests --filter StagefileLLBControlTests`. Runtime packet preparation and actual Linux execution are separate.

The local Docker-target journey reuses that same private daemon opt-in and
pinned Python base (no additional supervisor or BuildKit container is created).
Select only `runs and replaces a finite app on the local Docker target`.
It executes `wendy run --device docker` twice, checking exact application output
on each stream, clean finite exit, built image/source and container identities,
replacement, unchanged project inputs and an unrelated live HTTP sentinel.
Only natural completion is asserted; provider Ctrl-C/SIGTERM can leave apps running.
The normal scenario after hook removes only the fixture's containers, images,
project and private configuration. Run the fixture controls with
`swift test --package-path swift/WendyE2ETests --filter DockerTargetControlTests`.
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

The authoring specs drive the CLI through the session's 44-by-140 PTY. Each prompt
must appear in fresh output within eight seconds. The session records the transcript,
bounds the child at forty seconds, and reaps its process group on success, failure
and cancellation. The terminal screen supplies replies to color and cursor queries.
The wizard, editor and fresh project commands share one private scenario config
directory (0700) and file (0600). The fixture
checks the existing sandbox config for unsafe ownership, links and shared write access
and leaves its contents and permissions intact. The saved manifest must be an owned
single-link regular file. The observer compares the complete tree and exact file bytes.
Run the fixture controls with `swift test --package-path swift/WendyE2ETests --filter ProjectAuthoringControlTests`.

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

### Private radio workflows

These three opt-in tests require the isolated Linux hwsim fixture. It supplies
the client and two access points, private NetworkManager and D-Bus, an unrelated
saved profile, and the mounted association/profile verifier at
`/run/wendy-e2e-wifi`. Run each case serially with a fresh fixture, a local
managed Agent at `127.0.0.1:50051`, and per-test isolation.

| Opt-in | SwiftPM filter |
| --- | --- |
| `WENDY_E2E_QUALIFIED_WIFI_TABLE=1` | `connects to secured and open networks from the management table` |
| `WENDY_E2E_QUALIFIED_WIFI_TABLE=1` | `ranks and forgets saved networks from the management table` |
| `WENDY_E2E_QUALIFIED_WIFI=1` | `wendy device wifi connect../.connects to a WiFi network` |

The suite-qualified connect filter selects the device case even though the
Cloud suite defines a method with the same name. The table workflows use the
shared Swift PTY. Terminal bytes stay in memory for password-echo checks.
The verifier checks association, DHCP and a fresh challenge at the selected AP.
The saved-network case also checks cancellation, committed priorities and
forgetting against the private profile store.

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

The two Python resource apps also run on the private managed Linux fixture
described below. Their host-side fixture setup and process supervision run through
`swift-e2e-testing`; the app workloads themselves remain Python. Both cases run
attached with restart disabled and use the verdicts printed by the copied CI
programs. A physical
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
10 GiB free under `/tmp`, and free non-ephemeral IPv4 ports 25151–25152.
The preflight holds both wildcard listeners at the same time.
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

To exercise cleanup following an interrupted start, add
`WENDY_E2E_SIMULATOR_CLEANUP_CONTROL=true` to the same environment and select
`checks failed start ownership before simulator cleanup`. It starts two
disposable QEMU processes. One uses the saved PID and birth receipt, and one
uses the matching state PID and held run lock. The control checks that stale
identities preserve the live process and that a surviving lock preserves the disk.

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
service logs. The standard cached ROS CLI daemon in the original domain observes
both nodes before and after app removal.

`ROS2Fixture` owns host preparation, private socket and namespace checks,
project staging, resource snapshots, container commands and exact-owner cleanup.
The Swift fixture starts one small, owned Humble container in the talker's
network and IPC namespaces. Normal `ros2 node list --all` calls start and reuse
the ROS CLI's own cached daemon there; Swift verifies the container label, task
PID and process birth, then requires fresh samples from that same daemon. After
app removal, the same daemon must report both nodes absent continuously for
three seconds. Cleanup removes only the fixture's labeled container.
Humble's `ros2 node list --no-daemon --spin-time N --all` remains a separate
control: each call creates a new direct participant. The comparison test checks
half-second and two-second snapshots before and after removal, confirms their
direct participants differ, and records that each sees the same cached daemon.
Set `WENDY_E2E_ROS2_CLI_COMPARISON=true` and select
`ROS2CLIObserverComparisonTests` in the same private runtime to run these
controls. The fixture copies the talker's domain, RMW and CycloneDDS settings
into each container exec call. Direct snapshots do not substitute for the
continuous departure window.

The Go Tests workflow also runs `swift-e2e-testing ros2-interop` on Linux. That
internal command builds the Go fixtures and runs them with the real Humble
subscriber in loopback-only, wider-discovery and isolated-app containers. Swift
owns container setup, cleanup and required-pass checks. The RTPS temperature,
raw-byte and paired SensorLink contracts are asserted in Swift from structured
subscriber observations; Go supplies the package writer, simulated SensorLink,
Agent bridge and fixture processes. The Python ROS subscriber remains the
observer workload. These contracts are still being qualified in a live ROS 2
container. The command
requires Go and Docker, and treats skips or missing expected passes as failures.
Use `--scope` or `--pattern` to narrow a local diagnostic run.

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

For the isolated bridge app cases, set `WENDY_E2E_BRIDGE_CASE=egress` or
`WENDY_E2E_BRIDGE_CASE=avahi` and select `downloads a file through app bridge
egress without publishing its listener` or `discovers a private Avahi file
service and withdraws its registration` respectively.
Swift collects the shared Linux task, CNI, namespace, route and listener-owner
facts for the `NetworkAppFixture` services phase and the bridge app-facts phase.
It validates the bridge egress rule or Avahi socket, refused endpoints, and
payload digest before writing `network.json`. Swift writes the app project and
Compose files and checks the private runtime, endpoint process, interfaces,
routes and pre-deployment listener state. Bridge transfer receipts and
post-removal cleanup are also verified by the Swift fixture. The runner uses the Swift
`managed-agent network-preflight` command before test
setup. The same command accepts run, binary and pinned-image options for the
fixture's managed-Agent identity, namespace, container inventory, port and image
preflight; its existing no-argument runner invocation is unchanged. Host/offline
task, namespace, listener, pinned-image and managed-Agent checks, service observations,
stopped/removed-state checks and final cleanup are native Swift. The obsolete
`network_runtime.py` and `verify_managed_agent.py` helpers are removed.
HTTP/refusal probes and
project/lifecycle orchestration remain in their current fixtures.
`bridge_http.py` remains the deployed workload; no Cloud service is used.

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

For the local dashboard, also set `WENDY_E2E_DASHBOARD=true` and select
`shows a live device dashboard`. The Swift scenario drives a real terminal and
checks the selected app and its peer through HTTP and private containerd tasks.
It also accepts the existing dashboard Python opt-in for older launchers.

For `diagnoses and restarts a service group in interactive top`, set
`WENDY_E2E_INTERACTIVE_TOP=true` alongside the managed HTTP opt-in on local Linux.
The Swift scenario drives the production terminal in color. It checks the selected
service row, listeners and fresh request logs, stops and restarts both services,
and verifies through HTTP and containerd that the peer keeps its original instance
and process. The recording includes the raw PTY transcript. Older launchers can
continue to use the dashboard Python opt-in.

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
A separate full-body disabled spec retains companion version preservation:
Compose currently reports `latest` instead of configured `1.0.0` in inventory.
Other Compose cases leave that assertion to the disabled defect spec. To replay
that known failure, explicitly set both `WENDY_E2E_REPLAY_KNOWN_DEFECTS=true` and
`WENDY_E2E_HTTP_APP=true` and filter `preserves the companion version`.
The replay retains the original `1.0.0` assertion.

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

Before deployment the fixture's native TCP probe verifies that the process
sandbox returns `EPERM` for the broker ports, alongside the pinned target and
the target's live Bonjour service port. Swift collects the bounded Bonjour
snapshot without recording device identity data. This profile supports direct
Agent ports 50051 and 50052 and their TLS successors (through 50053), and a
Cloud endpoint on port 443. It requires a principal-bearing Bonjour advertisement.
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

Run the two offline LAN contact controls from the repository root with a local CLI:

```sh
WENDY_E2E_CONTROL_CLI=/absolute/path/to/wendy swift test --package-path swift/WendyE2ETests --filter LANNoCloudControls
```

The controls use synthetic credentials, two reserved loopback Agent ports, and a
separate Cloud listener. Each guarded command must produce zero contacts, and
the unguarded run must produce one.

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
needs systemd, unshare, tcpdump with immediate delivery, iproute2, curl, zlib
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

The interactive case additionally requires `WENDY_E2E_LOCAL_CHAT_INTERACTIVE=true`.
Swift drives the real session PTY and observes its fixed 48-by-128 terminal screen.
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
| `WENDY_E2E_TEST_TIMEOUT_SECONDS` | Suite deadline in seconds (`--test-timeout`), starting with `swift test`; companion-tool and CLI/Agent builds are outside it. 0 disables. |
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

The harness tool accepts `_limited-auth SOURCE` for validation alone and
`_limited-auth SOURCE DESTINATION` for a private copy on POSIX and Windows CLI
hosts. Run it as the original CLI user before changing `HOME`. Both paths
belong to that machine. Validation is silent on success, and the copy contains
exactly the bytes checked. The limited-mode cache preflight uses the same
validation and also requires the Wendy CLI's UTF-8 config and saved target
principal.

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

The Linux fixture control `DevCloudPrivateStoreControls` qualifies a private containerd
socket across two successive local Agents. Run the live control only in the reserved
disposable Ubuntu guest, inside the private PID, mount, network and UTS namespaces.
The fixture owner supplies `WENDY_E2E_DEV_STORE_CONTROLS=true`, an empty private
`WENDY_E2E_DEV_STORE_ARTIFACTS` directory, `WENDY_E2E_DEV_STORE_BIN_DIR` with
the built CLI and instrumented Agent, and the original namespace identities.
It uses loopback and an empty store. The signed Dev journey below retains its own opt-in.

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
The Swift scenario owns the full enrollment, roster, retirement and reset
lifecycle, including its private runtime and process receipts. It checks the
installed CLI profile, public device leaf and final reset state in process.
Offline profile, journal, process-failure and private-store controls also run in
Swift. Run them with `swift test --package-path WendyE2ETests --filter DevCloud`.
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
copies are removed independently of other cleanup. The Linux opt-in also
exercises a real private containerd across two disposable Agent lifetimes; the
ordinary `DevCloud` filter keeps its process and private-store controls offline.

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
The Bash runner builds or stages the Swift suite tool on the CLI machine for this
preflight. If that native command is unavailable, setup fails instead of using a
Python fallback. The preflight command has a separate 30-second deadline;
`--test-timeout` applies to the subsequent Swift test process.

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

Run `swift test --filter DeviceCachePreflightTests` to exercise the native
preflight against disposable CLI homes, including the local and staged-tool
runner paths.
To run the loopback trust regression, set `WENDY_E2E_CACHE_TEST_CLI` to an
ordinary Wendy CLI. From the repository root, build and select the optional
Swift gRPC fixture:

```sh
swift build --package-path swift/Scripts/Fixtures/PlaintextAgent --product E2EPlaintextAgent
export WENDY_E2E_CACHE_TEST_SERVER="$(swift build --package-path swift/Scripts/Fixtures/PlaintextAgent --show-bin-path)/E2EPlaintextAgent"
swift test --package-path swift/WendyE2ETests --filter 'real CLI retains authority'
```

An existing compatible server executable can also be supplied. With no
argument it binds a loopback TCP port; with one argument it binds the given
unused Unix socket path in a private directory. It prints the bound address on one line and answers the v1
`GetAgentVersion` RPC with `test-plaintext`. The control checks that a successful
plaintext response cannot authenticate a saved target binding, including with
two accounts. All profiles are synthetic.

On macOS and Linux, the Bash runner uses the native cache helper. Ordinary
preflight stages the CLI-side profile byte-for-byte, including multiple
accounts. Wendy selects the account. The Cloud read-only, LAN read-only, HTTP
app and Dev enrollment fixtures require a dedicated limited profile instead.
Both modes require the selected target's saved principal.

For SSH, the runner first looks for `swift-e2e-testing` and
`wendy-e2e-process` beside `wendy` in the CLI machine's `--cli-bin-dir`.
For a macOS coordinator and Linux CLI, install the matching Linux builds in a
private, writable CLI-side bin directory, or link both from the saved-context
fixture's `WENDY_E2E_CONTEXT_TOOLS_DIR`. Pass the writable directory to
`--cli-bin-dir`. The runner builds `wendy` alongside them.
If the pair is absent and the machines have the same OS and architecture,
it sends the two executables to a private temporary directory and checks
that both start. A Linux coordinator first tries a build with the Swift runtime
linked into both executables. The target needs compatible system libraries.
The CLI host still builds Wendy with Go and keeps the profile
locally. It needs no Swift compiler. Hosts without a compatible pair use
Python with the same profile mode.
A selected backend's failure ends the preflight.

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

For live local children, `signal(_:deadline:)` targets the leader only.
`interruptGroup(deadline:)` sends SIGINT to the original owned group while its
leader remains unreaped. Neither operation establishes a natural foreground exit;
group interruption also leaves the leader-only interrupt observation indeterminate.

For CLI validation that must avoid network contact, local macOS and Linux
sessions can use `runObservingConnections(executable:arguments:savedDefault:)`.
It replaces the `127.0.0.1:1` argument sentinel with an owned loopback listener,
proves a real handshake before launch, and writes the existing
`network-observation.json` counts after exit. With `savedDefault: true`, it
requires identical unauthenticated config/snapshot files and seeds a second,
independent listener into both before launch. The child receives only the CLI
fixture environment, including the resolved PATH and GOCOVERDIR, closed stdin,
and the owned runner's split output and ten-second deadline. Deadline failures
retain partial output and are explicitly rejected by `LocalCLIAssertions`.
For provisioned POSIX SSH validation, the normal `--cli-bin-dir` pair is probed
using an explicit observer capability identifier and sibling startup.
`supportsProvisionedConnectionObservation()` enables the same run call, with all
listeners, config changes and receipts on that host. An older or absent normal
pair retains the existing fallback. `WENDY_E2E_OBSERVER_TOOLS_DIR` is an optional
strict override; failed admission there fails the run. `WENDY_E2E_SSH_CONFIG` may
select a coordinator-side OpenSSH config. The private one-shot result is bounded
to 8 MiB, with five seconds to receive a request; missing executables and helper failures are distinct from CLI refusals,
and the ten-second child deadline retains partial output and `timedOut`.
Windows and unprovisioned SSH validation retain the existing on-session backend.

Persistent saved-context checks can instead keep a
`WendyE2ETCPConnectionObserver`, seed its `endpoint` before starting Wendy, and
call `drain()` between commands. `positiveControl` records the successful initial
handshake; each drain counts only subsequent queued connections and closes those
peers. Close the observer in `defer`; separate instances have independent queues.

For saved-context specs on a qualified SSH POSIX host, set
`WENDY_E2E_CONTEXT_TOOLS_DIR` to its absolute directory containing the prebuilt
`swift-e2e-testing` and `wendy-e2e-process` pair. No remote compiler is used.
`WENDY_E2E_SSH_CONFIG` optionally selects a coordinator-side OpenSSH config;
host-key verification stays enabled. The native backend requires an absolute,
isolated CLI HOME/work directory and keeps one private listener/file owner across
all calls. An explicitly configured helper failure fails the case. Without this
qualified pair, and on Windows, the existing on-session backend remains active.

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
