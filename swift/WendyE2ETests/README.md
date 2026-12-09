# WendyE2ETests

Swift end-to-end tests for the Wendy CLI and Wendy agent. The package runs the
real `wendy` binary, records every shell command, and writes artifacts for
local debugging, CI and AI review.

The harness is separate from the `.github/ci-tests/` integration suite for now.
Overlapping integration coverage is expected to move into Swift E2E specs over
time, so orchestration, assertions, artifacts and reporting live in one place.

## Philosophy

- **Real everything.** Specs run the real CLI against a real agent, real
  devices and Cloud. No mocks.
- **Data first.** Every command, its output and its outcome are recorded and
  aggregated so AI agents can consume and analyze them. The HTML report is for
  convenience and debugging.
- **Specs are documentation.** Test names read as behavior sentences and the
  comment above each test describes the product. The reference documentation is
  generated from them.
- **One language, as long as practical.** Fixtures, devices, assertions and
  reports are expressed in Swift, without external scripts.
- **Known bugs stay visible.** A known bug gets a spec that asserts the correct
  behavior inside `withKnownIssue`, linked to its issue. It runs on every pass,
  shows up as "Known" in the report, and flags an unexpected pass when the fix
  lands, so the marker can come off.
- **Why Swift.** Most of the harness and specs were written in early 2026, when
  the plan was to keep the majority of the product in Swift, including a
  potential SDK. Now that the product is mostly Go, the harness and specs might
  be ported to Go, too.

## Quick start

From `swift/`:

```bash
make e2e-test       # build the CLI and run the tests
make e2e-analyze    # aggregate, AI review, HTML report
make e2e-reference  # reference documentation from the spec source
```

`make e2e-test` builds the managed CLI into `go/bin` and writes attempt
artifacts under `Build/e2e`. It expects a Wendy agent already running on the
local machine. The other two open their HTML output when supported. The
analysis stages also run on their own: `make e2e-aggregate`, `make e2e-review`
and `make e2e-report`.

Building the CLI needs Node.js 22 and npm on the CLI machine's `PATH` for the
embedded UI. The harness checks this before building. CI installs them on the
runner. If `WENDY_E2E_CLI_ADDRESS` selects a remote CLI host, install them
there and make them available to its SSH login shell.

## Run one test

From `swift/`, repeating `--filter` for several filters:

```bash
bash Scripts/E2ETest.sh \
  --output-dir ../Build/e2e \
  --filter "wendy device info"
```

## Write a test

```swift
// WendyDeviceInfoTests.swift
@Suite
struct `'wendy device info'` {
    let scenario = CLIAndAgentScenario()

    /**
     Prints device information as JSON for automation.

     The command succeeds and emits no stderr diagnostics.
     */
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

This renders as `wendy device info prints JSON device information`.

- **One suite per file.** One flattened suite per command area, exactly one
  `@Suite` per source file. Related aliases or deprecated command areas get
  their own files. Name the file after the suite in PascalCase plus
  `Tests.swift`: `WendyDeviceInfoTests.swift`,
  `WendyAnalyticsStatusTests.swift`, `WendyJsonValidateTests.swift`.
- **Names form a sentence.** The suite name is the command phrase, the test
  name completes the behavior sentence. Keep command-mode flags of the same
  command in the test name, such as `'--json' prints CLI and system details as
  JSON` in `'wendy info'`. Use a separate suite only when the variant reads
  better as its own command, such as `wendy --version`.
- **Quote command fragments.** Inside backticked identifiers, wrap command
  fragments, aliases and flags in single quotes. The reference extractor turns
  them into Markdown code spans and HTML `<code>`. Use `'... subcommand'` for a
  related command under the same suite prefix, such as
  `aliases '... device apps list'` in `'wendy device ps'`.
- **Same behavior, same wording.** When related commands share a behavior, keep
  the suite structure, section order and test-name wording. Change only the
  quoted command fragment or the smallest phrase that tells them apart.
- **Doc comment, then body.** Put a Markdown-capable `/** ... */` block right
  before each `@Test`, written as concise product documentation. The body holds
  the precise requirements: exit status, stdout/stderr, JSON shape, filesystem
  changes, config mutations and failure behavior.
- **Direct assertions first.** Prefer plain `#expect` calls while a pattern is
  new. When it repeats, move it into a named helper so test bodies read like
  executable requirements.
- **Scenarios own setup and teardown.** Do not start sessions in suite `init`
  or `deinit`. The harness needs the `@Test` call site to choose the sandbox
  and recording paths.

`CLIAndAgentScenario` creates CLI and agent sessions, attaches the recorder,
installs the managed CLI on `PATH`, configures isolated `HOME` and `TMPDIR`, and
copies the auth fixture for authenticated tests. Its `before` and `after` hooks
take scenario-specific target setup and cleanup. `after` runs even when setup
or the body fails. The original failure wins unless cleanup is the only one.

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

## Known bugs and disabled specs

Agreed behavior that is not implemented yet gets a disabled spec stub. A good
stub names one user-visible behavior and captures the important setup, action,
output and side effects.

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

A known bug is not a stub. Its spec asserts the correct behavior inside
`withKnownIssue`, linked to the issue, and runs on every pass. The report shows
it as "Known" and flags an unexpected pass once the fix lands.

## Reference

Everything below is reference material.

### Running

`Scripts/E2ETest.sh` is the preferred runner. It builds the Go CLI into `go/bin`
or `WENDY_E2E_CLI_BIN_DIR`, creates isolated CLI and agent run directories, puts
the managed `wendy` binary first on `PATH` and passes machine metadata into the
Swift tests. It writes xUnit output, command recordings, replay scripts, AI
review Markdown and HTML reports.

#### Go source coverage

Local coverage is opt-in (`--coverage` or `WENDY_E2E_COVERAGE=true`). Combining
it with `--parallel` is an error. CI collects it only in some runs, see
[CI](#ci). For example, two local CLI tests:

```bash
bash Scripts/E2ETest.sh --coverage --no-managed-agent \
  --output-dir ../Build/e2e \
  --filter "prints CLI and system information" \
  --filter "prints JSON info for automation"
```

Use `--managed-agent` on an isolated Ubuntu host to include the managed Go
Agent. Existing device Agents are never replaced. CLI-only runs record the
Agent as uninstrumented. Remote CLI transport and managed macOS Agent coverage
are unsupported. The runner builds dedicated binaries under the attempt's
`coverage/bin` and leaves ordinary build outputs alone. Both modes use one
normal sequential Swift suite invocation and its native xUnit output.

**Intervals.** `CLIAndAgentScenario.run` owns coverage. The managed Agent is
started and checked for readiness before measurement. It resets before scenario
setup and exports after all scenario-owned hooks, body and teardown, including
cleanup after a partial setup failure, while still alive. It stays alive
through attempt finalization. All CLI sessions of a scenario share one interval
and its recorder's native coverage directory. The product suite uses one
scenario per command-bearing test. Overlapping or repeated intervals are
rejected. Background Agent activity during an interval is included. Swift
process startup/discovery, Agent initialization and Swift-only work outside
scenarios are excluded. The private Unix socket control, CLI invocation
receipts and instrumentation hooks exist only in `e2e_coverage` builds.

**Incomplete evidence.** Skipped tests and Swift-only controls have no interval
and keep their skipped/no-data labels from native xUnit. A fatal suite-process
crash stops the remaining suite. The durable active receipt permits a
best-effort Agent export, but interrupted or unexecuted work is explicitly
incomplete, never inferred passed. Missing counters, crashed participants and
timeouts stay explicit incomplete evidence and do not hide the original test
failure. `coverage/source.json` keeps suite capture completeness. There is no
separate runner or test-list/XML assembly.

**Collection.** The shell and Make entry points only coordinate. Their private
`_capture` CLI calls collect in Swift. There is no public coverage command
family. Files are listed under [Coverage files](#coverage-files). CI packages
the native paths, plus startup native evidence, losslessly in
`coverage/go-native.tar.gz`. Ordinary tar hard links store byte-identical
metadata once and restore every test's original paths. From the downloaded
attempt directory:

```bash
tar -xzf coverage/go-native.tar.gz
sha256sum -c coverage/native.sha256
```

Standard Go coverage tools work on the unpacked directories. The run-level
`coverage/coverage.out` combines test evidence by source with Go's
`covdata merge -pcombine`, so shared CLI/Agent packages have one denominator.
Percentages are covered statements divided by statements, including zero-hit
packages linked into the measured binaries, never averages of tests. Scope is
platform-specific coverage of linked main-module Go packages. Third-party
dependencies, unlinked packages and non-Go source are outside it.

#### Aggregate and display

With the matching source checkout:

```bash
swift run swift-e2e-testing aggregate --package-dir . --output-dir /path/to/runs \
  /path/to/swift-e2e-tests.RUN.TARGET.0001
swift run swift-e2e-testing report --run-dir /path/to/runs/swift-e2e-tests.RUN
```

`aggregate` saves per-test participant/completeness summaries, derives
per-attempt source totals and computes one consolidated native source union
with Go covdata `-pcombine`. It verifies source identities, immutable revisions
and linked file/package scopes before combining attempts. Incompatible evidence
is incomplete, not a smaller successful denominator. Uncollected attempts or
targets are listed as `not-collected` and do not invalidate a compatible union.
A requested capture missing provenance or counters stays `incomplete` and fails
aggregation. New runner metadata records `coverageRequested` even when
preparation fails. Derivation never changes capture records or execution exit
status, so restoring matching source and evidence permits a clean retry.
Derived participant states go into summaries and test coverage metadata.
Generated Go files and test-only hooks are excluded by file from the
handwritten-source totals. Non-Go and unlinked source are outside the overall
build scope.

Aggregation compacts each input attempt in place. It omits binaries (after
recording hashes and settings) and reproducible per-test profiles, and stores
native files in `coverage/go-native.tar.gz` with hard links for repeated
metadata. SHA-256 manifests are verified before originals are removed. Native
data stays lossless: `tar -xzf coverage/go-native.tar.gz` inside the downloaded
raw attempt restores the original paths. Reaggregation reads that archive in
scratch space, without new test execution or a permanent unpack. Supply all
raw attempts of a run when reaggregating coverage, or a fresh output directory
for a subset.

Report reads saved totals and renders `source.html` for complete run and
target profiles. Hover or focus a target row for the source report and the
plain-text function list. Reaggregate to generate a missing function list. If a
source refresh fails, report keeps the previous page and omits its link. Diff
appears in comparison mode. Older runs show saved totals even without the
matching source checkout.

**Split checkouts.** Pass `--repo TESTED_REPO` to aggregate, review and report.
Report uses the measured Go source for source views and
`TESTED_REPO/swift/WendyE2ETests` to join Swift tests to outcomes and
recordings. `--tests-dir` narrows that selection. When attempts record a
revision, report checks the checkout revision and verifies the selected
`*Tests.swift` files against its Git blobs before joining test cards. Changes
elsewhere in the checkout do not matter. Templates, prompts and executed tools
come from the trusted `--package-dir`. The review harness starts in the trusted
tooling repository. The workflow materializes the tested revision, including a
synthetic merge, from validated raw Git blobs without running checkout or
archive filters.

#### Optional Git comparison

Aggregation uses the Git range convention of the optional AI `review --diff`:

```bash
swift run swift-e2e-testing aggregate --package-dir . --output-dir /path/to/runs \
  --diff origin/main...TESTED /path/to/swift-e2e-tests.RUN.TARGET.0001
```

`BASE...TESTED` resolves an immutable merge base, `BASE..TESTED` uses the
explicit base. TESTED must match the recorded run revision. Reaggregate with
another base to change the comparison without rerunning tests. Revisions,
source/profile identity, metric results and spec entries are saved in
`diff.json` and `coverage/summary.json`. No patch, patch archive or whole-patch
AI prompt is stored. The unreleased earlier patch-file/reference-comparison
interface is gone. Full reference generation stays independent.

Only explicit input requests a comparison: `--diff RANGE` locally, or the PR
range the analyzer already selected for its AI review. There is no push/main
fallback. Problems are informational labels. There are no coverage thresholds
or gates. Wrong revisions or an unresolvable range give an unavailable
comparison and a stderr warning, without failing otherwise valid aggregation
or changing test outcomes.

Changed-code coverage intersects the new-side added/changed line ranges of
`git diff --unified=0` with Go coverage block spans. Each block's statements
count once, and a block is covered when its counter is positive. **This is a
block/line overlap approximation.** Comment or formatting edits inside a block
may count, and whole blocks contribute, including several on one physical
line. No semantic Go lexer or AST filter is used. It intentionally replaces the
old token-based metric, and results need not match it.

Excluded are removed lines, `_test.go`, `testdata`, the repository's
`go/internal/testfixture/` test helpers, generated files (header or
`linguist-generated` attribute), nonproduction paths and test-only hooks. The
Closed-device CLI test helper (`go/internal/cli/closedtest/closedtest.go`) is
excluded when absent from the measured binaries. Production `go/` paths such as
simulator code stay eligible. Changed eligible files absent from the measured
build are explicitly incomplete. No eligible blocks means **Not applicable**,
never 100%.

Saved metadata keeps spec-comparison entries and their independent extraction
status. HTML shows the full current suite without Added/Changed/Removed
highlights or a Removed-spec section. Those annotations are deferred. AI review
keeps its `--diff RANGE` behavior and can inspect the matching repository plus
recorded results. It is not needed to collect, aggregate or display coverage.

#### Remote device

From `swift/`:

```bash
make e2e-test-wendy DEVICE=wendyos-raspberry-pi-5.local
make e2e-test-linux DEVICE=my-linux-box.local
make e2e-test-macos DEVICE=mac-mini.local
```

#### CI

The **Swift E2E Tests** workflow collects Go coverage on its active Ubuntu
route only for direct nightly (03:17 UTC) and manual runs. Main push/build and
reusable Build/release calls run without coverage, including manual Build
dispatches. The workflow aggregates and renders its artifact automatically,
also for failed test runs.

| Input | Effect |
| --- | --- |
| `quiet=true` | Skips AI/GitHub/Slack reporting, which is on by default. |
| `diff_base_ref` | Requests the comparison against this base and the tested head before rendering. Empty leaves changed-source comparison uncollected. |
| `tests` | Omit for the full isolated Ubuntu suite. |

The Mac, remote and Windows routes stay paused. Never run the full suite on a
shared Mac. Framework checks use real instrumented Go fixtures in the Swift
`native Go coverage` and aggregate comparison suites, apart from product specs.

The previous process-per-test implementation took 7.6 minutes for the E2E step
on [main, Build run45633937865](https://github.com/wendylabsinc/WendyOS/actions/runs/45633937865)
and 18.1 minutes in
[coverage run45386626330, Swift E2E Tests](https://github.com/wendylabsinc/WendyOS/actions/runs/45386626330).
These are observed runs, not a controlled benchmark, and say nothing about the
current single-suite scenario implementation.

#### Direct test invocation

To debug the harness itself, run `swift test --filter WendyE2ETests` from this
package with the environment the wrapper would provide. Prefer the wrapper for
normal development.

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

Authenticated tests copy `CLI_AUTH_CONFIG_PATH` into sandbox directories. Keep
the fixture out of version control and remove stale sandboxes when no longer
needed.

### Environment

| Variable | Purpose |
| --- | --- |
| `WENDY_E2E_RUN_ID` | Explicit run/attempt identifier. |
| `WENDY_E2E_OUTPUT_DIR` | Root directory consumed by `Scripts/E2ETest.sh`. |
| `WENDY_E2E_RUN_DIR` | Run directory consumed by the Swift test harness. |
| `WENDY_E2E_TEST_FILTERS` | Comma-separated test filters. |
| `WENDY_E2E_CLI_RUN_DIR` / `WENDY_E2E_AGENT_RUN_DIR` | Role run directories consumed by scenarios. |
| `WENDY_E2E_CLI_BIN_DIR` | Directory of the managed `wendy` binary. The runner builds the CLI there instead of `go/bin`. |
| `WENDY_E2E_CLI_AUTH_CONFIG_PATH` | Dedicated Wendy CLI auth config fixture for authenticated tests, see [Auth config](#auth-config). |
| `WENDY_E2E_CLI_ADDRESS` | Optional SSH host for the CLI machine. |
| `WENDY_E2E_AGENT_ADDRESS` | Optional SSH host for the agent/device machine. |
| `WENDY_E2E_DEVICE_ADDRESS` | Device address for CLI commands while the agent session still runs locally. Must not include credentials. |
| `WENDY_E2E_MANAGED_AGENT` | Build and launch a local `wendy-agent` process for the run. macOS uses the real WendyAgentMac app, so native file sync and app lifecycle coverage match production Mac behavior. Linux/WendyOS use the Go daemon. |
| `WENDY_E2E_CLI_OS` / `WENDY_E2E_AGENT_OS` | Override the known machines' OS metadata: macOS, Linux, Windows or WendyOS. |
| `WENDY_E2E_ISOLATION` | Sandbox mode, see [Sandbox isolation](#sandbox-isolation). |
| `WENDY_E2E_PARALLEL` | Enables parallel test execution when the runner supports it. |
| `WENDY_E2E_TEST_TIMEOUT_SECONDS` | SwiftPM test process timeout in seconds. 0 disables it. |
| `WENDY_E2E_VERBOSE` | Print every machine command before it runs. |
| `WENDY_E2E_COVERAGE` | `true` is equivalent to `--coverage`. |
| `WENDY_E2E_CLI_DEVICE_CACHE_FIXTURE` | Same as `--device-cache-fixture`, see [Device cache fixture](#device-cache-fixture). |
| `WENDY_E2E_PYTHON_WHEELHOUSE` | Absolute path of the offline wheelhouse on the CLI machine, see [Python scaffold checks](#python-scaffold-checks). |

#### Sandbox isolation

| Mode | Behavior |
| --- | --- |
| `per-test` (default) | Each test gets separate CLI and agent sandboxes. Use it for parallel-safe runs. |
| `per-run` | Tests share stable role sandboxes for the run. In serial runs, each role sandbox is reset before a test's first command. |
| `none` | The harness does not override `HOME`, `TMPDIR` or the working directory. Existing machine state is used directly. |

#### Auth config

Authenticated scenarios copy `WENDY_E2E_CLI_AUTH_CONFIG_PATH` into the test
sandbox. Without it, the runner uses the CLI user's `~/.wendy/config.json`
where possible. Prefer a dedicated E2E fixture config to your live one. Do not
commit fixture configs, and keep credential-related values out of shell history.

#### Device cache fixture

For repeated explicit-device inner loops with the Bash runner, add
`--device-cache-fixture /absolute/path/to/e2e-target-cache.json` (or
`WENDY_E2E_CLI_DEVICE_CACHE_FIXTURE`) alongside `--device-address`. It needs
`per-test` isolation and an unmanaged explicit target. Unset
`WENDY_AGENT_SOCKET`: the runner, preflight and opted-in scenario reject this
ambient override because it bypasses the explicit device address.

The supplied auth fixture must already hold a saved device principal for the
explicit target hostname. The CLI parses and enforces that binding on every
connection. Cache metadata never creates or replaces identity bindings, and a
cached `mtls: true` is a routing hint, not proof of an authenticated
connection.

A missing fixture is prepared. After a successful `device info --read-only`
preflight in a temporary HOME, the first run writes target-only, untrusted
`devices.json` address hints, paying the normal cold lookup cost. Later runs
seed the preflight HOME from the fixture and check reachability with the real
CLI and its saved binding. Each run writes a separate refreshed snapshot that
tests copy into their own HOME. No TLS session cache, pin store or extra
credentials are copied. The preflight has its own 30-second deadline.
`--test-timeout` applies to the Swift test process that follows.

Only scenario calls with `run(useDeviceCache: true)` use the snapshot, so far
the explicit-device and non-interactive device-info specs. Discovery and other
scenarios stay cold. The prepared fixture is immutable and bound to the exact
target argument. Use a named LAN target that the CLI persists in its discovery
cache, since IP literals produce no entries. Malformed or mismatched fixtures
fail setup. The CLI keeps its stale-address fallback. Remove a stale fixture to
prepare a fresh one instead of paying for fallback repeatedly. Use a dedicated
path, never your personal `~/.wendy/devices.json`, and do not commit fixture
files. The PowerShell runner does not prepare these fixtures.

#### Python scaffold checks

The first-app Python scaffold checks (default parsed build settings and
optional installation) need Python 3.11+ on the CLI machine. They check this
before scaffolding and report how to select a supported `python3` on `PATH`. CI
that selects either check must provision that interpreter. The installation
check also needs an offline wheelhouse and venv/ensurepip tooling. Provision the
wheelhouse once in an isolated fixture directory and pass its absolute path on
the CLI machine as `WENDY_E2E_PYTHON_WHEELHOUSE`:

```bash
python3 -m pip download --no-cache-dir --only-binary=:all: \
  --dest /path/to/isolated/wheelhouse hatchling==1.27.0
WENDY_E2E_PYTHON_WHEELHOUSE=/path/to/isolated/wheelhouse \
  bash Scripts/E2ETest.sh --output-dir /path/to/evidence \
    --no-managed-agent --filter "installs and runs the generated Python"
```

The spec creates a per-test virtual environment, installs with `--no-index`
and runs the installed console script outside the source tree. Without the
fixture only this spec is skipped. Parsed build settings stay covered.

### Artifacts

#### Attempt directory

`Scripts/E2ETest.sh` writes one attempt directory under the output directory.
Attempt-level artifacts stay at its root. Suite directories use the test file
stem without the `Tests` suffix, dasherized. Test directories use the
dasherized test name.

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

The attempt ID is `<workflow-name>.<run-id>.<target-name>.<attempt-number>`,
for example `swift-e2e-tests.local0000.macos-15-to-wendyos-raspberry-pi-5.0001`.

#### Aggregate run directory

`make e2e-aggregate` or `Scripts/E2EAggregate.sh` maps one or more attempt
directories into a run directory. It keeps attempt-level artifacts apart from
per-test observations:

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

`attempts/` keeps every attempt-root artifact except `observations/`, so
preflight logs and metadata stay attached to the attempt. The test root gets a
copy of `test.json`. `make e2e-review` (a single AI review pass) and
`make e2e-report` add files at the run root.

| File | Content |
| --- | --- |
| `recording.md` | Human-readable command log. |
| `recording.sh.txt` | Replays the captured `sh()` calls in order for manual debugging. |
| `source.md` | Extracted test source range, including the DocC/spec comment above `@Test` when present. Kept apart from recordings so transcripts stay focused while review still has the source. |
| `source-index.md` | Lists the source artifacts for AI and human review. |
| `<run>/review.<reviewer>/<slug>.md` | Run-level AI review issue files, from `make e2e-review`. |
| `<run>/review.md` | Compact Markdown aggregate of the review that can be posted as a CI comment. |
| `<run>/index.html`, `<run>/review.html` | Rendered report, from `make e2e-report`. |

Attempt, overview and AI review JSON schemas live in `Support/Schemas/`. The
coverage schema describes the source manifest, captured test records, and
attempt and aggregate summaries. The diff and test schemas describe the saved
comparison and observation metadata.

#### Coverage files

| Path | Content |
| --- | --- |
| `coverage/bin` | Dedicated coverage binaries of an attempt. |
| `coverage/source.json` | Source/build provenance and suite capture completeness. |
| `coverage/tests.json` | Interval receipts. |
| `observations/<suite>/<test>/coverage/go/` | Native metadata and counters per test. |
| `coverage/go-native.tar.gz` | Lossless archive of the native paths. |
| `coverage/native.sha256` | SHA-256 manifest for the native files. |
| `coverage/coverage.out` | The run's one overall profile. |
| `coverage/functions.txt` | The run's plain-text function list. |
| `coverage/summary.json` | Saved totals and scope, plus comparison results. |
| `coverage/targets/<target>/` | Attempts merged by target, for multiple targets. |
| `attempts/<target>/<attempt>/coverage/` | Individual profiles, for multiple attempts. |
| `diff.json` | Saved Git comparison. |
| `source.html` | Source report for complete run and target profiles. |

A single-attempt run shares its run artifacts with that attempt and target.

#### Reference directory

`make e2e-reference` renders static reference documentation from the suite and
test documentation comments of the current E2E source, independent of any test
run. It writes local files and opens `index.html`. It starts no web server or
network listener.

```text
Build/Reference/
├── index.html
└── <suite>.html
```

`swift-e2e-testing reference --spec-review` (or `--include-disabled-state`)
adds static availability metadata to HTML, Markdown and JSON. Ordinary output
omits it.

| Availability | Source |
| --- | --- |
| `enabled` | No recognized availability trait restricts the declaration. It does not mean the test passed or its runtime prerequisites are met. |
| `disabled` | Unconditional `.disabled`. It takes precedence over conditional traits. |
| `conditional` | `.enabled(if:)`, conditional `.disabled`, closure conditions and predicate overloads, including a reason followed by a closure or predicate expression. |

The generator never evaluates Swift expressions, even literal booleans. Suite
traits are inherited. The trait source is kept as `availabilityReason`,
including any literal explanation, without evaluating interpolation or computed
reasons. Generic argument lists inside traits are not parsed. Commas in
`.disabled(Reason<Int, String>.comment)` can make it conservatively
`conditional` (unknown), even when Swift resolves it to an unconditional
comment. A parenthesized generic expression works because its commas are
grouped. Other supported computed comments stay unconditional, without
typechecking or evaluating their expressions.

`Entry.availability` and `Entry.availabilityReason` are additive API. The
`isDisabled` initializer and property remain, but false alone is not evidence of
enablement. Setting it explicitly resets availability and clears its reason.
JSON with availability metadata adds `availability` and `availabilityReason`
(when present). It keeps `isDisabled` for static enabled or disabled entries
and omits it for conditional ones, so they cannot be mistaken for enabled.
Consumers that require that key must migrate to `availability` before reading
conditional entries.

The extractor follows the repository convention: standalone `@Suite` / `@Test`
attributes followed by backticked `struct` / `func` names, one flattened suite
per command file. A small lexical scanner balances function bodies and
attributes across ordinary, raw and multiline strings (including
interpolation), quoted identifiers, line comments and nested block comments. It
handles a function's opening brace on a later line. It is not a complete Swift
parser. Regex literals, inline attribute/declaration layouts, custom or
qualified availability traits, nested suite inheritance and conditional
compilation are not interpreted. Keep availability traits directly in the
suite/test attribute.

Recognized unterminated `@Test` / `@Suite` attributes fail file/directory
parsing and the CLI with a source path and line diagnostic. CLI directory
output validates all sources before writing any file. The nonthrowing
`parseSource` API returns no documents for this error, not a partial reference.
Use the throwing `parseFile` API for diagnostics. Other Swift syntax errors are
outside this bounded validation.

### Session API

`WendyE2EMachine` describes a command target: `id`, `name`, `os`, tags,
`isLocal`, optional SSH user and resolved address. The known machines are
`WendyE2EMachine.current`, `WendyE2EMachine.cli` and `WendyE2EMachine.agent`.
`WENDY_E2E_CLI_OS` and `WENDY_E2E_AGENT_OS` override their OS metadata.
Supported values are macOS, Linux, Windows and WendyOS.

`WendyE2ESession` runs commands on a machine. It runs them locally for a local
machine. For a machine created or configured with an address, commands run over
SSH and include the configured user when present.

```swift
let cli = try await WendyE2ESession.begin(for: WendyE2EMachine.cli)
try await cli.sh("wendy --version")
try await cli.end()

// Cleanup-safe lifetimes:
try await WendyE2ESession.with(
    WendyE2EMachine.cli,
    WendyE2EMachine.agent
) { cli, agent in
    try await cli.sh("wendy --version")
    try await agent.sh("nc -z 127.0.0.1 50051")
}
```

The no-callback forms of `sh` and `pty` require the command to succeed. Use the
callback form when a command may fail or needs assertions. Use `pty` for
commands whose behavior depends on an interactive terminal.

```swift
try await cli.sh("wendy --json device info") { result in
    #expect(result.status.isSuccess)
    #expect(result.stderr.isEmpty)
}

try await cli.pty("wendy device info") { result in
    #expect(result.status.isSuccess)
}
```

The single-string forms of `sh` and `pty` send the same text to POSIX shells
and PowerShell. Use them only for commands portable across the machines under
test. Otherwise provide both variants. The session picks `posix` for macOS,
Linux and WendyOS, and `power` for Windows. The variant form also takes
callbacks.

```swift
try await agent.sh(
    posix: "nc -z 127.0.0.1 50051",
    power: "Test-NetConnection -ComputerName 127.0.0.1 -Port 50051"
)

try await cli.sh(
    posix: "printf 'hello\\n'",
    power: "Write-Output hello"
) { result in
    #expect(result.normalizedStdout == "hello")
}
```

`WendyE2ESession.wendyCacheDirectory` returns the Wendy cache path for the
session's machine OS and environment.
