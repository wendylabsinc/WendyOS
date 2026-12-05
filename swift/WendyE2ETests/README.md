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

### Run a single test or suite

From `swift/`:

```bash
bash Scripts/E2ETest.sh \
  --output-dir ../Build/e2e \
  --filter "wendy device info"
```

Repeat `--filter` to pass multiple test filters.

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

### Run the HTTP app lifecycle specs

`WENDY_E2E_HTTP_APP=true` opts into uniquely named real-device app fixtures
from `.github/ci-tests/http-app-loop`. Select an explicit WendyOS device and
an isolated CLI HOME. This fixture accepts plain dotted LAN hostnames or IPv4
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
  --filter 'A03 A06 A07 A08 A18 local roles keyless and owner handoff stay Closed'
```

With the current main runner, add `--coverage` for native Go counters. The
scenario runs the same production Agent binary with private config, telemetry
and data directories and loopback ports, with `network-access=local`, host
admin/sensor sockets disabled, kernel log collection disabled and a private
unused containerd address. That supported policy limits listeners, discovery
and USB interface maintenance; it does not isolate outbound traffic. The Agent
still performs its ordinary Roughtime requests. The journey
checks the initial Open-to-Closed transition, role management, viewer log replay,
keyless restarts and owner handoff; cleanup disposes its Closed private state.
Missing consent is refused in both human and JSON formats. Build-host marker,
full four-key inventory and ordinary unsupported exports stay unchanged on
refusal. Historical successful reopen/reclose is excluded. A mistyped teammate public-export path must report
the exact local-file error without changing sorted inventory; retrying its valid
export must grant the intended role. Every fixture Agent must exit normally and,
when instrumented, provide native counters matching the runner binary's hash.
`auth-modes-agent-processes.json` and a cleanup receipt record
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
exported replacement bytes/digest. A fourth foreground operator `wendy run`
forwards a benign stdin value, checks its stdout acknowledgment and running HTTP
effect, then quits normally. A keyless app log subscription observes the owned
instance before keyless-off, ends within fifteen seconds, and refuses a fresh
reconnect. The same serving instance and trusted roles survive; a subsequent
operator deployment after keyless-off starts the separate A09 revocation case. The base registry tier remains stopped-only.
This requires containerd's standard client FIFO directory `/run/containerd/fifo`
to be provisioned for the ordinary Agent user in the disposable guest. The
registry/chunk tier also needs an externally owned, writable private
`/var/lib/wendy` tmpfs: forced chunking uses `/var/lib/wendy/chunk-staging` and
`/var/lib/wendy/chunk-index.db`. This prerequisite applies to chunk delivery as
well as the namespace tier’s local socket paths. The provisioner owns this
mount and its teardown. The test adds no sudo and never uses a host runtime. Cleanup stops/reaps only exact owned
tasks and apps, including failed starts.

A30 requires both `WENDY_E2E_AUTH_MODES_SEED=true` and
`WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT=true`, runner isolation, and an explicit
executable `WENDY_E2E_AGENT_BIN_DIR`. Start the stock runner inside a disposable
mount namespace with an empty, guest-user-owned 0700 `/config` tmpfs mounted
`nodev,nosuid,noexec`. Set `WENDY_E2E_AUTH_MODES_SEED_FIXTURE` to a JSON descriptor
containing `disposable: true`, actual `outerMountNamespace` and
`innerMountNamespace` IDs (`mnt:[…]`), and the basename `outerSentinel` whose
outside contents the provisioner verifies remain hidden and unchanged. Missing
or invalid opted-in setup fails. Select A30 narrowly so other disposable-Agent lifecycles do not consume its seed.
A30 retains unusable truncated, BOM and unknown-field seeds protectively Closed,
then tests a valid seed against a read-only private destination with its local
network policy still readable. The installation-specific write error must retain
the original source and leave state/applied marker absent. Restored permissions
allow normal startup to consume exact owner bytes, 0600 modes and SHA-256 receipt. Cold starts retain ownership and later owner/operator changes;
same-owner and distinct fresh-installer pending seeds are removed without
replacing them; the fresh caller remains untrusted. Product Go unit definitions
retain their exact helper branches; the native write error reaches atomic install
rather than the unit test’s regular-file parent, which startup rejects earlier. Cleanup reaps the
owned Agent and removes only its exact seed. The provisioner unmounts and
removes its owned mountpoint. This is Closed-only behavior, separate from the
three deferred assisted USB cases; no image, disk or successful reopen is used.
A29 uses only its own private store and valid backup: truncation occurs while the
Agent is stopped. Truncated, group-writable, incompatible-role, missing-owner and
unrecognized-shape fixtures retain their exact bytes/modes while the same live
PID refuses them protectively.
The valid backup restores identical Closed owner/operator roles and inventory.
A temporarily read-only private config directory must reject owner keyless writes
without changing the stored bytes, inventory or live PID. Permissions are always
restored; successful keyless on/off persists through new Agent processes and a
separate cold start. The private Closed state is disposed. Reuse requires a wipe;
this case does not reopen the device or establish wipe/enrollment evidence.

WDY-4446's explicit desktop-alias early-refusal assertion runs by default. Only
the exact alias-not-found route after an otherwise successful manifest lookup is
a known issue through unconditional strict `withKnownIssue`; a fixed result is an
unexpected pass. Mixed alias outcomes, catalog warnings, setup/tool errors and
changed identity stay red. Swift runs the commands through
`AuthModesDirectCLI.run` with a 20-second private owned-process timeout and
compares the native identity observations before classifying each actual result.
Agent-only Linux Desktop/Unitree installation previews remain no-write checks.

`WENDY_E2E_AUTH_MODES_LAN_FIXTURE=/private/lan.json` selects native Linux
first-view Open discovery before its first Close, then Closed discovery. Start
the stock runner as the ordinary user inside the
provisioned Agent mount/network scope, with the disposable-Agent flag and explicit
Agent binary directory. The descriptor supplies distinct typed Agent/client/outer
namespace IDs, `agentIP`, `clientIP`, `clientPrefix`, `nativeInstance`,
`avahiBrowse`, `avahiLibraryPath` and `clientBus`. Both peers have no default route.
Private `/var/lib/wendy` and `/run/wendy-agent` tmpfs directories are empty 0700;
`/etc/avahi/services` is empty 0755 on a private tmpfs. The provisioner supplies
normal Avahi and D-Bus services in disposable root filesystems with private
accounts/runtime paths, restricted to the paired interfaces, and owns teardown.
The test installs only its absent packaged service template. A real client-side
DNS-SD resolution binds the instance/address to Agent-authored access/TLS/port XML.
A single bounded passive readiness check distinguishes only the exact packaged
initial record from the matching Agent-written SRV/TXT, with Agent liveness;
unrelated observations remain failures. Open JSON and fresh human views require
the actual target, unprovisioned glyph and no Closed legend. This does not prove
missing access TXT or Enrolled display; their Go selections stay. Local UDS
status reports operator without setting the LAN marker; authenticated
viewer info/log replay records the actual Agent PID. Fresh trusted-browser PTY
and pipe JSON discovery check the exact target. The browser starts without a
discovery cache; its own cached target is checked before the second view. Only
WDY-4450's exact warm missing-marker result is inside strict `withKnownIssue`;
correct behavior is an unexpected pass. Setup, parser, transport, state and
cleanup checks remain ordinary failures. Per-PID lifetime and exact owned-path
cleanup receipts are saved. This is private virtual LAN evidence, not physical
advertising or Cloud proof.

`WENDY_E2E_AUTH_MODES_NAMESPACE_FIXTURE=/private/namespaces.json` remains the
separate synthetic offline Enrolled fixture. Its descriptor supplies external
`agentPrefix`/`clientPrefix`, `agentIP` and private runtime/XML paths.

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
owner Yes consent on the disposable Agent. The additional
`WENDY_E2E_AUTH_MODES_NO_USB_FIXTURE` descriptor gates A28's real two-stage Lite
picker: `disposable`, `noUSBPassthrough`, current Linux `bootID` and ordinary
`uid` must match an externally verified private guest. Only known virtual USB
input/root hubs and no USB serial ports are allowed, checked before/after both
commands. The same actual release-catalog board must refuse `--close`, then
report no board during normal discovery without it, before Wi-Fi/enrollment or
firmware writes. A missing catalog row or unsafe guest is no installation proof.
The original product unit remains; no physical board is attached for this test.
The same 0600 identity traverses both
desktop choices and establishes the confirmed Closed owner; cleanup disposes its
private state. Navigation waits for the selected desktop row before Enter.
Linux instructions must include `--network-access network`; Mac instructions
must describe first-launch network consent. Both selected-machine headings and
both actionable `--close` refusals are checked without running the printed command.
`WENDY_E2E_AUTH_MODES_INSTALLER_CATALOG=true` enables the non-flash installer
validation case's optional Pi drive `--close` refusal against an absent private
path; it requires the catalog,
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
`WENDY_CONFIG_DIR` override is used for the five-call comparison. A separate A27
case checks an explicitly pinned disposable profile under ordinary and actual
sudo calls. Source/coverage paths must remain accessible.
Before ordinary creation, sudo show and non-flash installer entry points must
refuse to create a key. After creation, sudo must preserve the exact identity,
owner UID and 0600 mode and announce its fingerprint before unsupported-storage
refusal. Only observed, exact test-created identity/config artifacts are deleted;
the external provisioner owns namespace teardown. Public CLI counters and a
separate cleanup receipt are retained, with no private key bytes in recordings.
Each elevated invocation uses a fresh private `GOCOVERDIR`, held open across
the CLI lifetime, and a before/after native-file manifest: one invocation PID must match its counters. Only its new
regular receipt/counter/metadata files are pinned with `O_PATH`/`O_NOFOLLOW`;
privileged ownership/mode changes target those live descriptors through procfs.
Verified files are handed back to the ordinary UID and imported into the normal
scenario directory. Existing covmeta is deduplicated
only after identical bytes/hash, preserving its owner. The ordinary UID must
read/hash imported files before the runner’s unmodified aggregate/archive. An
invocation that exits without counters retains its matched readable receipt and
fails. Identity files never participate in this handoff.

[AuthModesCoverage.json](AuthModesCoverage.json) maps all 31 approved scenarios to
implemented assertions and explicitly unfinished/external sub-assertions. It is
not a results file. The 207-row frozen matrix is independent of the runtime
permission table. Its 1,242 decisions prove admission to inert handlers, and
12 registered unmapped unary/stream calls prove refusal before entry. Neither
establishes physical operations. This PR's local run exercises no hardware method
rows. Every matrix row remains hardware-unverified by that run, even if its
isolated admission succeeds. Live CLI recordings establish the specific commands
and effects observed; they do not claim wire attribution for all 207 rows.

The two historical successful-reopen A23 Swift dispatches are removed; their Go
bodies and original receipts remain. The map links their immutable source and
assigns no current A23 coverage. Owner reopen refusal through CLI and Agent,
Closed persistence across reconnect/restart, private-payload denial and a separately qualified wipe before
reuse remain unproved. The historical polling source preserves traceability to
[WDY-4393 — Owner CLI can keep treating a reopened device as Closed after polling
during restart](https://linear.app/wendylabsinc/issue/WDY-4393/owner-cli-can-keep-treating-a-reopened-device-as-closed-after-polling)
and its fix in [WendyOS #3165 — Fix Closed-device reopening and redirected key imports](https://github.com/wendylabsinc/WendyOS/pull/3165).
The normal-entry enrollment test protects the fix in
[WendyOS #3071 — feat(cli): use, manage and install Closed devices](https://github.com/wendylabsinc/WendyOS/pull/3071)
for [WDY-4392 — CLI refuses to enroll a Closed device with its verified owner key](https://linear.app/wendylabsinc/issue/WDY-4392/cli-refuses-to-enroll-a-closed-device-with-its-verified-owner-key).
Its isolated Cloud intentionally denies enrollment authority after local ownership
passes. It never labels a partial synthetic enrollment as success.

The physical suites and their historical evidence are retained under one serialized
`AuthModesLiveAcceptance` parent. Do not run that selector under the current wipe
contract: shared acquisition/cleanup can reopen a Closed target, and A26 constructs
an Open origin through successful reopening. Those paths need a qualified
wipe-and-reprovision lifecycle before a future authorized live run. Serialization
prevents overlap but does not resolve that contract gap. Existing gates remain.

The retained interface uses `WENDY_E2E_AUTH_MODES_LIVE=true`, an exact
`--device-address`, and `WENDY_E2E_AUTH_MODES_TARGET` pointing to a private JSON
file with these fields; this documents the historical interface, not a run recipe:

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
another process against the same target concurrently. The historical journey
requires an independently observed Open baseline and reconciles a prior journal
before preparing keys. That reconciliation can itself reopen a Closed target;
it must not be used as recovery under the current contract. Historical failures
retain the journal and credentials. No fault injection, privileged shell, updater,
recovery boot or automated flash is performed.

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
private keys are never printed. `AuthModesLiveAcceptance` remains the retained
selector; its switches do not authorize a run while acquisition/cleanup can reopen
Closed state. Cloud and reboot cases retain their existing additional gates.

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
