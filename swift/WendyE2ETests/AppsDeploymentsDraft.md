# Apps & Deployments test guide

Sources on `kb.apps-and-deployments.1`, based on
`b9dcee95facd2f9ab5bee8e95d427abce1c5268a`. The original handoff was compile-only.
Subsequent authorized regular runs and their failures are recorded separately in
local attempt artifacts. Commands below require the relevant operation and
device authorization; opt-in flags alone do not provide it.

## Coverage and counts

There are **95 Swift test declarations in 16 command/Console suites**. All have
actual logic and explicit opt-in gates. There are no disabled or empty stubs.
The two excluded scenarios are interactive publish/registration prompts and the
interactive deploy review. Their scripted counterparts remain covered.

| Tier | Declarations | What the bodies exercise |
| --- | ---: | --- |
| Local CLI validation | 11 | Missing input/confirmation, invalid project/required names/services, exact deployment syntax and rotate identifiers |
| Cloud/CLI/device | 73 | Public operations, actual catalog/registry/history/report reads, authenticated uncached promotion, scripted first builds and independent HTTP responses; includes additional dedicated fleet, service-control, reboot, second-operator and natural-sweep opt-ins |
| Real browser DOM | 7 | Rendered catalog/access/settings/releases, rollout and history, waiting/failed states, removal/deletion/detach and pending device work |
| Isolated protocol/signing | 4 | Real Agent/CLI logic with synthetic in-process peers and deterministic test-only barriers; **not live Cloud/containerd coverage** |

All former parameter values now have independently named, nonparameterized
Swift declarations. Each declaration owns one recording/coverage interval.
This preserves all eleven former variants without changing the collector or
hiding later arguments. These are source counts, not passing results. Four Go
top-level isolation cases underlie the four Swift wrappers and are counted
once, not added again; the bad-data wrapper retains all six existing subcases.

Twenty declarations use Cloud-only acceptance fixtures, including nine new
operator cases for status/history, install/start/stop intent, confirmation, rollback range, release reuse,
assigned-app deletion and actual retention limits. Existing terminal device
response, removal, rotation and independent HTTP assertions remain intact.

`refuses unmatched tags and sites without creating assignments` publishes once
and independently tries an unmatched tag, an unknown site and a real empty
owned site. Each refusal identifies the selector; subsequent catalog and
paginated app/device-state reads require zero deployments and assignments.
It uses the pure catalog fixture: a native Dev owner session, layout A, Python
and the built public adapter, including normal Site create/delete permissions.
No device address, asset, LAN pin, fleet manifest or membership/tag edits are
required. The site-only lease uses the existing atomic receipt writer, verifies
the created site through ListSites, cleans up even after prepare fails, refuses
to delete a site that gained members, and verifies absence after deletion.

File-mounted encrypted secrets are a current operator-fixture gap. The pinned
CLI assignment path does not provision or forward secret values. Verified
managed delivery and a supported operator producer are prerequisites for their
actual file/lifecycle acceptance. The ordinary direct-run case checks that an
app with no secrets still responds; it does not establish secret-file behavior.

## Local command transport controls

The eight `AppsDeploymentCommandTests` are local POSIX fixture controls, outside
the operator counts above. The shared native session deadline retains cwd/env,
the 1...600-second range and 180-second default, partial separate streams,
timeout 124 and owned-process cleanup. Ordinary command diagnostics remain;
auth-status observations use private recording and sanitized failures. Controls
check real CLI success/refusal, FIFO timeout, unrelated-process safety and
private output without a Cloud account or device. Run with the normal harness:

```sh
bash swift/Scripts/E2ETest.sh --output-dir Build/apps-command-controls \
  --filter AppsDeploymentCommandTests --no-managed-agent --no-parallel \
  --isolation per-test
```

## Swift port inventory

Swift paths below are under `Tests/WendyE2ETests/`. Device workloads and
package-level Go timing tests remain in their original languages. Thirty-nine
local macOS checks passed (3 builder-orchestration, 3 small-image, 4 TCP,
7 observer, 2 large-layout, 6 OCI, 5 project, 8 deadline, 1 coverage lifecycle), alongside real small-image
build/export/runtime verification and a default-size padded preparation.
The subsequent promotion-file slice passed 19 affected local checks, including
real compiled A/B binaries, independent system-hash receipt equality and
regular-marker preservation/refusal. The full builder run also included
real CLI init, compiled A/B samples, independently hashed ARM64/AMD64
OCI bytes, an exported image and real padded single-layer output. Cloud/device bodies compiled but were not run
for this port. Unlisted platform/runtime paths remain unverified. Swift Crypto is attached only to the Apps
test target. `AppsOCIFixtureTests` runs without Docker; optionally set
`WENDY_E2E_APPS_OCI_LAYOUT` to a real exported layout for its additional control.
For `AppsPublishNetworkFixtureTests`, only the real loopback-upload control
requires `WENDY_E2E_APPS_NETWORK_CONTROL_PORT` set to an exclusively reserved
local port; command/EOF/CSV controls need no Cloud account or port. Run these
through the normal harness with `--no-managed-agent --no-parallel --filter
AppsPublishNetworkFixtureTests`.

`AppsTCPFixtureTests` uses an exclusively reserved
`WENDY_E2E_APPS_TCP_CONTROL_PORT` for its three socket controls. TCP probes use
macOS system `nc`/`dscacheutil`, or Linux `netcat-openbsd` (`nc.openbsd`)/`getent`,
under the native 180-second operation budget. Linux execution and stalled
DNS/blackholed-route timing remain unverified; Mac listener/refusal/retry and
logical-deadline controls passed. No device restart was run for this port.

`AppsSmallLayoutPreparation` builds the retained Go/Dockerfile samples through
normal Docker commands; [small fixture instructions](../../.github/ci-tests/apps-deployments-small/README.md)
list the new output, public socket/plugin references and exclusively reserved
port. It retains the versioned tags, A/B/fail layouts and `local-verification.json`
contract while removing only its containers and temporary builder.
`AppsSmallLayoutFixtureTests` additionally needs the successful output root for
its real response-mismatch cleanup control. No Cloud account is needed.

`AppsBuilderFixtureTests` uses the same public Docker socket/plugin references
without an account or device. Reserve the local runner and engine, then select
`--no-managed-agent --no-parallel --filter AppsBuilderFixtureTests` through the
normal harness. Its native per-test config/plugin setup, real Go/Buildx output,
A/B version checks and exact cleanup run locally; the Cloud publish/promote
actions and device convergence are outside these controls. Filesystem/plugin
refusal happens before Docker/body entry; body failures retain their diagnostics
while cancellation-independent cleanup removes only the generated builder.

`AppsDeploymentFilesFixtureTests` uses an exclusively reserved
`WENDY_E2E_APPS_FILE_CONTROL_PORT` for its real local Go HTTP control; the
other file controls need no port, account or engine. The session-file slice
passed 23 affected checks and four final checks. Missing/unreadable/malformed
regular receipt hints retain the previous best-effort decoding; unsafe content
paths remain fixture errors. Marker checks are metadata-only POSIX predicates.
These controls verify local files and the sample response, not Cloud cleanup.

`AppsPublishWorkspaceTests` exercises real local CLI/Git and session directories
without an account, engine or port. Its final affected cohort passed 23 checks;
`AppsFleetLeaseFileTests` separately validates eight metadata cases in one
control, with the actual Go restore left intact. Workspace tests stop before
Cloud creation/publication; lease tests do not establish fleet restoration.

The portable session-file, project, lease, CLI/Git workspace and native deadline
cohort passed 21 controls on Ubuntu 24.04 ARM64, including the real local HTTP
sample, permission failures, receipt decoding, FIFO deadlines and private
recording. The deadline control holds its unrelated process in a separate native
scope. Its eight controls also passed on macOS. No fixture skips occurred;
macOS-only observers/preparation, Docker, Cloud and device cases were not selected.
These are local fixture checks, not additional operator declarations or coverage.

`AppsArtifactTests` has six self-contained local controls using a real compiled
ARM64 image, tar layer, OCI graph and independent system checksums. An optional
private receipt replay reads in place with private command recording. All seven
passed, alongside 14 existing OCI/deadline checks; no authenticated GetArtifact
call was run for this slice. Run with `--filter AppsArtifactTests`; normal Go,
tar and system SHA-256 tools suffice, without Docker, Cloud or a device.

`AppsCatalogTests` has five local public-principal interpretation controls.
Run with `--filter AppsCatalogTests`; no Cloud account or device is needed.
The operator spec retains its app-owner binding assertion; these controls and
separate isolated adapter parity checks do not establish live authentication.

`AppsSelectionStateTests` has eight local paging/projection controls. Run with
`--filter AppsSelectionStateTests`; no Cloud account or device is needed.
The real selector spec keeps its independent catalog assertion and requests
all raw pages from the existing authenticated adapter. The local controls
validate interpretation and command failures, not authenticated API behavior.

| Source / remaining boundary | Swift fixture / status and next validation |
| --- | --- |
| `WendyAppPublishTests.swift`, inline project JSON | Ported to `AppsProjectFixture.swift` / `AppsFixtureFiles.swift`; real init/settings, invalid data and scoped-file controls passed |
| `WendyAppPromoteTests.swift`, inline config/bake-A/edit-B | Ported to `AppsProjectFixture.swift`; actual sample binaries report A/B while the retained A binary stays A |
| `AppsFixtureFileHash.swift`, regular-file SHA-256 | `AppsFixtureFiles.Directory.sha256(_:limit:)` returns lowercase hex and `Int64` size using the existing bounded chunk reader and target-local Crypto. The OCI digest wrapper retains its prefix, Layer result and 1 GiB limit. Five local file-hash controls and six OCI controls passed on macOS; no guest, remote snapshot or Cloud path was run |
| `WendyAppPromoteTests.swift`, inline cached OCI rehash | Ported to `AppsOCIFixture.swift` / `AppsFixtureFiles.swift`; chunked Crypto SHA-256, exact descriptor sizes, nested/platform selection and corruption/FIFO controls passed; no Docker inspection |
| `.github/ci-tests/apps-deployments-small/build.py` | Retired; `AppsSmallLayoutFixture.swift` / `AppsSmallLayoutPreparation.swift` use actual Go/Buildx/Docker, streamed OCI validation, baked versions, independent HTTP, boot-ID controls and wait/log failures; owned image Os/Architecture/ordered RootFS.Layers match the exported config. Real macOS preparation and refusal/cleanup controls passed |
| `.github/ci-tests/apps-deployments-small/large-layout.py` | Retired; `AppsLargeLayoutFixture.swift` / `AppsLargeLayoutPreparation.swift` prepare padded single-layer images through the normal harness with native directory bootstrap. The actual default 48 MiB entry and thirteen existing archive/overlay/refusal/compression/OCI controls passed on macOS, with independent descriptor/diff-ID/payload checks, unchanged source and exact staging cleanup. One more host shell callsite retired; no additional Python/Go/transport retirement or live/Linux result |
| `.github/ci-tests/apps-deployments-small/observe-publish.py` | Retired; `AppsPublishNetworkFixture.swift` uses canonical owned processes, actual PID-scoped nettop rows and native timeline reads; real loopback bytes, command exits/EOF/timeout/cleanup and passive observer-failure controls passed on macOS; no Cloud regression rerun claimed |
| `AppsLargeLayoutFixture.swift`, layer compression redirect | Native gzip argv uses `--keep` in the owned staging directory, preserving the raw tar for its independent diff ID. Three compression, two real padded-layout and six OCI controls passed on macOS, including byte parity with stdout mode and missing/existing-output refusals. The existing 120-second process scope/cleanup remains; one host shell launch retired, no additional Python/Go retirement or live/Linux result |
| `AppsLargeLayoutFixtureTests.swift`, archive/control setup | Scoped writes and native mkdir/cp/mv/chmod/tar argv replace nine preparation shell callsites. Twelve independent tar/hash/find/pipe and mixed assertion/cleanup command strings remain verbatim; assertion counts are unchanged. Proper original and native cohorts each passed the same two real ARM64-layout controls, retaining metadata, server/version/ELF, overlay modes, padding and refusal checks. Exact scoped cleanup and unchanged input bytes/modes/timestamps were verified; runner released. No additional Python/Go/transport retirement or live/Linux-runner result |
| `go/cmd/e2e-apps-fixture/main.go` | Remaining: Swift public Cloud/registry reads, pagination and cleanup with normal native auth. The current Go adapter resolves legacy token references through the normal getter in its per-RPC memory snapshot, without refresh or Save; unreadable/empty items fail at `saved_session_token`. This compatibility fix retires no Go code |
| `main.go::artifact`, current proof derivation | Current Swift consumers request `artifact-raw`; `AppsArtifact.swift` decodes the original manifest bytes once, derives SHA-256 with Crypto, checks the registry claim and separately observed release digest, and retains exact bytes/image naming. `AppsArtifactTests.swift` uses real ARM64/tar/OCI inputs and independent system hashes. Legacy `artifact` and its `computedDigest` remain for historical readers; compatibility computation is not retired or accepted as current proof. Authenticated GetArtifact remains Go |
| `main.go::material`, identifier normalization | Current `material` remains the single identifiers-only operation. `AppsKeyMaterial` derives sorted unique arrays in Swift with exact UTF-8 ordering; Go sorting/deduplication is removed. Only key identifiers cross the adapter boundary, never wrap/sealed-key contents. Five local normalization controls and isolated actual-adapter parity/privacy checks passed; authenticated GetMyWraps and its narrow privacy projection remain Go |
| `main.go::catalog`, public self identity | Current `catalog` observations return only self-binding principal type/ID; `AppsCatalog.swift` derives the unique nonempty user using exact byte equality, ignoring any legacy `operatorId` claim. Five native controls and actual-adapter legacy/raw parity, missing-user, ambiguity and ordinary RPC-failure controls passed locally. Go’s unique-user projection is removed after checking that historical readers use their own preserved binaries; authenticated reads, paging and app-scoped bindings remain Go. No native authentication or Cloud acceptance result is claimed |
| `main.go::operatorProfile`, public profile interpretation | `AppsOperatorProfile.swift` derives the unique user and registered-key row count from narrow public evidence, checks the returned user ID, and retains exact byte equality. Five native controls and actual-adapter before/after RPC controls passed locally. Three authenticated reads, the user ID needed to route GetUser, designated-email equality and privacy projection remain Go. No native authentication or Cloud acceptance result is claimed |
| `go/cmd/e2e-apps-fixture/auxiliary.go` | Remaining: Swift disposable-asset fixture with exact ownership and absence checks |
| `go/cmd/e2e-apps-fixture/approved_devices.go` | Remaining: Swift signed-identity fixture; preserve declared target pins |
| `go/cmd/e2e-apps-fixture/fleet.go` | Remaining: `AppsFleetFixture.swift` public clients, atomic leases and exact restoration |
| `go/cmd/e2e-apps-fixture/selectors.go` | Current selection consumer requests nonsecret raw row/paging evidence; `AppsSelectionState.swift` validates scope, every stream frame/offset page, removed-row inclusion and token completion before deriving counts. Eight local controls passed, including an empty page before its advertised total and failed/timeout reads. The obsolete `selection-state` dispatcher/count projection is retired. Authenticated paging, owned empty-site preparation and cleanup remain Go; isolated public-contract RPC controls validate raw paging, with no live Cloud/auth validation |
| `go/cmd/e2e-apps-fixture/selectors_test.go` | All 199 lines remain Go transport tests; 0 retired. Native transport qualification remains open for all seven outcomes: complete empty; complete multipage including later device rows; reject premature first/later empty deployment pages; fail closed on deployment-stream errors, device-page errors and repeated device tokens. Today’s Go transport and Swift consumer passes do not close these native-transport requirements; no shipping response/output hook is added |
| `go/internal/cli/cloudrequest/e2e_apps_sites.go` | Remaining: equivalent constrained public signing client; no credential export |
| `AppsDeploymentFixture.swift` / `AppsDeploymentObservations.swift`, five auth-status shell calls | Ported to `AppsAuthStatusFixture.swift` using native argv, per-command native config references and private recording. Five real CLI controls plus eight deadline/privacy controls passed on macOS, including literal config paths, deferred session PATH, invalid override-key refusals, unchanged metadata files, JSON stderr/refusal and a genuine config FIFO. Overrides inherit the resolved session and remain literal argv values. Run `--filter AppsAuthStatusFixtureTests` with the normal local harness. Native fixture correction; no new Python/Go/transport retirement or saved-account/Keychain/Cloud/device/Linux result |
| `AppsDeploymentFixture.swift`, HTTP observer shell command | `AppsHTTPFixture.swift` uses native curl argv with the same session cwd/environment, 2 s connect, 3 s transfer and 180 s outer deadlines. Runtime-only guard, polling, separate streams and nil on command/JSON failure remain. Five macOS controls passed with the real sample version/configuration, prior-command parity, HTTP 503, refused/silent endpoints and malformed body; eight deadline/privacy controls also passed. One host shell invocation retired, no Python/Go retirement or Cloud/device coverage; Linux runtime validation remains open |
| `AppsDeploymentFixture.swift`, host ledger/project/last-applied files | Ported to `AppsProjectFixture.swift`, `AppsDeploymentFilesFixture.swift` and descriptor-scoped `AppsFixtureFiles.swift`; original HTTP fields/ledger bytes, append creation and write-permission failures retained. Missing/unreadable/malformed regular receipt hints remain optional; fresh runtime/revision assertions and retry loops remain unchanged. Metadata-only markers match `test -f`; content operations refuse links/FIFOs. Local session/HTTP/legacy-compatibility controls passed; Cloud cleanup unexecuted |
| `AppsFleetFixture.swift`, lease-presence shell predicate | Ported to `AppsFixtureFiles.regularFileExists`; its local control matches actual `test -f` across all eight missing/content/permission/type/link cases. `AppsFleetLeaseFileTests.swift` additionally replaces three setup shell calls with scoped files/native rm/mkfifo/chmod/ln argv, preserving relative links and the unrelated control. The independent POSIX comparator remains and rejects timeout/unexpected exit codes. Fourteen affected macOS controls passed; no new Linux result. It does not parse or approve the lease; real Go restore, ownership, partial retry and A/B/C/public-v2 assertions remain unchanged and were not run locally |
| `AppsDedicatedDeviceFixture.swift`, ordinary SSH/systemctl/ctr commands | Remaining argv orchestration and a separately authorized dedicated-target validation; retain real boot ID, service restoration and image-record assertions |
| `AppsDeploymentFixture.swift`, inline socket probe | Ported to `AppsTCPFixture.swift`; actual hostname/numeric connections and occupied/refused states passed; signed target checks still precede Cloud writes |
| `AppsBuilderFixture.swift`, shell workspace/config/plugin/builder guards | Ported to descriptor-scoped `AppsFixtureFiles.swift`, native Go/Docker argv and exact per-test builder cleanup; real publish/promote setup, A/B/cache distinction, successful/failed build cleanup and unrelated-resource preservation passed. Shell orchestration only; no additional Python retirement |
| `AppsSmallLayoutPreparation.swift` / `AppsBuilderFixtureTests.swift`, host setup | Scoped files and native argv replace eight setup shell callsites; both original 30-second init limits and real HTTP/wait/log/refusal/cleanup assertions remain. Actual Mac Docker/Buildx baseline and native cohorts each passed the same seven declarations, including fresh A/B/fail preparation and retained A versus changed B. Independent OCI/server/version/ordered diff-ID checks passed; exact original image/container/builder inventories survived cleanup, owned tags were removed and runner/engine/port claims released. No additional Python/Go/transport retirement or authenticated Cloud/device/Linux-runner result |
| `AppsSmallLayoutFixtureTests.swift`, control setup and oracles | Scoped files/native argv replace four setup-only shell calls. Two intentional `cat`/`test` filesystem assertions remain verbatim; all three 30-second observations and real Docker refusal/HTTP/container-cleanup bodies remain. Proper original and native cohorts each passed the same four declarations with fresh A/B/fail preparation. Exact image/container/builder/volume-name/network inventories survived owned cleanup and all claims were released. No additional Python/Go/transport retirement or saved-account/Cloud/device/Linux-runner qualification |
| `WendyAppPublishTests.swift`, per-case shell workspace/branch setup | Ported to `AppsProjectFixture.swift` fresh directory + real `wendy init --here` through POSIX `env -C`, and Git argv. Local controls verify inferred ID/platform, copied settings, actual unborn branch, unchanged control, existing/unsafe directory refusal and real Git errors; Cloud creation/publication assertions remain untouched and unexecuted |
| `WendyAppPromoteTests.swift`, shell hash/comparison/ownership marker | Ported to `AppsProjectFixture.swift` / `AppsOCIFixture.swift` / `AppsFixtureFiles.swift`; streamed exact hashes retain the existing receipt files, changed-B remains required before promotion, and the regular ownership marker keeps existing bytes. Real A/B compilation, independent system checksum, retained-A and FIFO/symlink/control checks passed on macOS; shell orchestration only |
| `AppsSystemdOutageFixture.swift`, inline host probe | Ported to `AppsTCPFixture.swift`; retry transition/logical expiry controls passed; target-side timer/control remains unchanged |
| `AppsSystemdOutageFixture.swift`, inline target control | Remaining: supported target recovery timer and verified restoration, under separate run authorization |
| `.github/ci-tests/apps-deployments/browser/observe-dom.mjs` | Remaining: shared Swift browser fixture with real loaded DOM, privacy and bounded polling |
| `.github/ci-tests/apps-deployments/main.py` | Retained device HTTP workload and its Dockerfile |
| `.github/ci-tests/apps-deployments-small/main.go` | Retained versioned device HTTP workload and its Dockerfile |
| `AppsOCIFixtureTests.swift`, control corruption and multiarch blob copy | Scoped Swift reads/writes replace three more shell callsites, restore owned bytes after a throwing body and stream each required AMD64 blob. The affected cohort passed 13 local macOS controls with one optional private-receipt skip; a focused copy retry independently checked all source/destination hashes. Original mismatch and selection assertions remain; no additional Python/Go or transport retirement, Linux or live result |
| `AppsOCIFixtureTests.swift`, control cleanup and remaining file setup | Native argv/scoped files replace the final six explicit shell callsites in this control file: symlink/FIFO setup, supplied-layout copying and cleanup. Fourteen local macOS controls passed with one optional private-receipt skip, followed by a focused cleanup check covering retries, existing/dangling aliases and a preserved sibling image/control file. Metadata absence accepts only missing-file errors. Ordinary Go/tar/cp/rm/mkfifo/system hashes remain; no additional Python/Go or transport retirement, Linux or live result |
| `AppsDeploymentFilesFixtureTests.swift`, file/marker control setup | Scoped files and native argv replace six setup shell callsites while retaining actual `cat`/redirection/`test -f` comparison oracles, all six marker types and the original two-second unsafe-file bound. Thirteen macOS controls passed, including both real sample HTTP versions/configurations on a reserved local port, ledger retry/concurrency/permissions and optional receipt semantics. The POSIX marker comparison rejects timeout/unexpected status; children stopped and the port was free after cleanup. Ordinary tools and sandbox evidence remain; no additional Python/Go/transport retirement or live/Linux result |
| `AppsProjectFixtureTests.swift`, project/A-B and refusal/file control orchestration | Scoped files, `AppsProjectFixture` and native argv replace all sixteen shell callsites across the five controls: real CLI initialization, sample compilation/version checks, unsafe-file setup, atomic-file checks and owned cleanup. Sixteen macOS project/workspace/deadline controls passed with independent system checksums, retained A, original two-second unsafe-file bound and unchanged public source/marker/receipt. Actual system `find` requires success and no atomic remnants; owned links/FIFOs/outputs were verified absent after cleanup. Ordinary Go/CLI/Git/OS tools remain; no additional Python/Go/transport retirement or live/Linux result |
| `AppsIsolationFixture.swift`, host Go-binary launcher | Native `env -C` argv preserves the fixed binary/package paths, resolved session environment and isolation opt-in. The original 45-second Go test limit and a 180-second native process deadline bound execution; exact PASS, skip/no-test refusals, four-name allowlist and all six bad-data subcases remain. The existing benign resume declaration and eight deadline/privacy controls passed on macOS using a freshly compiled in-tree binary; the prior binary was restored. One host shell callsite retired, no Python/Go/transport retirement. The three Agent aggregates and Linux launcher were not run for this slice |
| `AppsOCIFixtureTests.swift`, control setup/build/archive/size/hash/copy | Native scoped files and argv replace six host shell callsites. Real ARM64/AMD64 Go output, tar, `wc` and independent system SHA-256 remain; six OCI and six artifact controls passed on macOS, with one optional private-receipt skip. Independent system oracles remain; no additional Python/Go retirement, Linux or live result |
| `go/internal/agent/services/apps_operator_isolation_test.go` | Retained through `AppsIsolationFixture.swift`; internal timing has no equivalent public operator control |
| `go/internal/cli/commands/apps_resume_isolation_test.go` | Retained through `AppsIsolationFixture.swift`; deterministic confirmation/signing barrier remains package-local |

The remaining Go adapter uses `wendycloud.v2`. The checked-in
[Swift Cloud clients](../WendyAgentCore/Sources/WendyCloudGRPC/Proto/cloud)
use `wendycloud.v1` with integer organization IDs, so matching RPC names do
not establish compatibility with UUID-based v2 requests. This finding is limited
to WendyAgentCore, not all available Swift generation. A replacement must match
the exact [shared-contract pin](../../Proto/shared-grpc-api-contracts.sh), including
`SignedRequest` mutations, streamed offset pages and token-paged bindings,
history, device rows and artifacts. Removed-history visibility, revision/config,
lifecycle and site fields must survive decoding. The separate E2E
package does not currently link that client target; registry, IAM and Site
clients were not found in the inspected generated Swift target. Each remaining
capability still needs an equivalent supported CLI surface or v2 client
integration, normal credential references, pagination and the existing
verification/signing/cleanup behavior. Generated stubs do not supply a tested
saved-account selector, TLS/DPoP transport or operator signer; a backend package
is not a fixture dependency. The existing Go CLI/fixture path supplies these
today. Per-capability native integration remains to be validated; this source
audit adds no runtime pass or retirement.

## Known product issues and genuine fixtures

Only the observed assertion is inside each linked `withKnownIssue` block, using
Swift Testing's strict default (`isIntermittent: false`). A corrected result is
an unexpected pass that requires removing its marker. Setup, real commands,
timeout guards, response decoding, independent observations and cleanup stay
outside every marker.

[WDY-4383 — Dev registry cannot list an app’s published artifacts](https://linear.app/wendylabsinc/issue/WDY-4383/dev-registry-cannot-list-an-apps-published-artifacts)
is resolved in the live registry. On December 1 the strict marker produced an
unexpected pass; it was removed and the ordinary spec passed with two freshly
published owned apps. Both app-scoped lists must contain exactly the expected
release, complete upload and matching blob count, and exclude the other app.
Timeouts, failed RPCs, invalid JSON and incorrect metadata remain real failures.

- [WDY-4384 — CLI requires --move to redeploy to a device after its old deployment was removed](https://linear.app/wendylabsinc/issue/WDY-4384/cli-requires-move-to-redeploy-to-a-device-after-its-old-deployment-was):
  Cloud-only release reuse binds only command success after the exact stale
  assignment refusal for the owned target/app/removed deployment is verified.
  The refusal path checks unchanged removed history, empty targets, no
  replacement deployment and the readable retained artifact. A successful
  command checks the new deployment and release before unexpected-pass detection.
- [WDY-4459 — `wendy app deploy --wait` exits 0 when a target device reports failed](https://linear.app/wendylabsinc/issue/WDY-4459/wendy-app-deploy-wait-exits-0-when-a-target-device-reports-failed):
  the existing single-target failing-start example marks only its real nonzero
  exit assertion. It first deploys baked version 3.0.0 with `--wait
  --wait-timeout 15s`, rejects wrapper timeout and pending results, requires the
  exact one-device/one-failed summary from deploy and show, and verifies revision
  1 plus the selected device's app, deployment, release, manifest digest,
  `APPLY_OUTCOME_APPLY_FAILED`, report timestamp and nonzero postbox correlation.
  It also checks that the owned application has no HTTP response.
  **Observation limit:** the current public `AssetApp` snapshot has no
  `START_FAILED` reason or reported revision field. Revision/history and the
  fresh app/release/manifest/correlation identify this attempt; APPLY_FAILED
  rejects PULL_REFUSED and other rejection outcomes, but cannot distinguish
  every import/configuration/start failure. This does not claim that a
  START_FAILED reason has been independently observed.

[WDY-4376 — Online WendyOS devices reject the Cloud deployment checkpoint and never start the app](https://linear.app/wendylabsinc/issue/WDY-4376/online-wendyos-devices-reject-the-cloud-deployment-checkpoint-and)
blocks runtime prerequisites; it is not evidence that each downstream runtime
assertion is defective. Those setup/convergence failures remain red, including
in the full removal/reuse variant. No blanket marker is applied.
[WDY-4385 — CLI refuses to create an app with an initial App operator grant](https://linear.app/wendylabsinc/issue/WDY-4385/cli-refuses-to-create-an-app-with-an-initial-app-operator-grant)
subsequently passed with the fixed product. Its APP-scoped operator-binding
assertions remain unmarked.

`WENDY_E2E_APPS_FAILURES` is no longer a gate. Its six former consumers are:

| Example | Actual prerequisite retained |
| --- | --- |
| Single failed start; failed replacement; desired/reported failure status | Base opt-in plus nonempty `WENDY_E2E_APPS_LAYOUT_FAIL` |
| Console failed replacement | Browser fixture plus that failing layout (also uses working A) |
| Mixed successful/failed rollout | Fleet and dedicated-device fixtures; normal A uses the declared target boot ID |
| Registry unavailable | Base fixture and layout A; only that command points to loopback port 1 |

An absent failing layout skips the four layout consumers with an explicit
fixture reason. A supplied invalid path/image fails real setup. All other
opt-ins describe real fixture capabilities: native identities/keys, builder,
fleet, browser, SSH/service/reboot controls, hourly sweep or isolation peers.
No fixture requirement is replaced with a bug skip.

### Minimal single-target WDY-4459 fixture

Use the normal serial harness with `--no-managed-agent --no-parallel
--isolation per-test --device-address <approved LAN target>`. Supply:

- `WENDY_E2E_APPS_DEPLOYMENTS=true` and `WENDY_E2E_APPS_LAYOUT_FAIL` pointing to
  the extracted, real ARM64 3.0.0 failing-start layout built from the in-tree
  sample below. This declaration needs neither A nor B.
- `WENDY_E2E_APPS_TENANT_UUID`, `WENDY_E2E_APPS_CLOUD_GRPC` (the intended Dev
  endpoint), `WENDY_E2E_APPS_ASSET_UUID`, and the matching device address.
  For a non-Pi target, supply `WENDY_E2E_APPS_DEVICES_PATH` with the approved
  asset/host/architecture/device type; otherwise the fixture checks Pi/ARM64.
- `WENDY_E2E_APPS_ACCOUNT` and `WENDY_E2E_SAVED_CONFIG_DIR` referencing a fresh
  normal saved Dev operator session and native keys. No credential exports.
  The existing legacy single-session fixture mode remains supported separately.
- A local POSIX CLI host with the matching `wendy`, Python 3, curl, the built
  in-tree `Build/e2e-apps-fixture` public client adapter, ordinary verified
  Cloud/registry/device connectivity, app creation/publication/deployment/delete
  permissions and functioning managed delivery. The independent random HTTP
  port must be free. Checkpoint/setup failures remain real failures.

No fleet, second identity, browser, SSH, reboot or builder opt-in is needed.
The ordinary fixture restores the selector and deletes only its owned app;
cleanup failures stay visible outside the marker.

## Sustained registry upload fixture

The long-upload declaration uses only the pure catalog fixture and
`WENDY_E2E_APPS_LAYOUT_LARGE`; it creates no deployment or device workload.
Build a new layout from the verified small A image without changing A or any
old large-image regression evidence:

```sh
WENDY_E2E_APPS_PREPARE_LARGE_BASE=/absolute/verified/A \
WENDY_E2E_APPS_PREPARE_LARGE_OUTPUT=/absolute/new/large-layout \
  bash swift/Scripts/E2ETest.sh --no-managed-agent --no-parallel \
    --filter AppsLargeLayoutPreparation
export WENDY_E2E_APPS_LAYOUT_LARGE=/absolute/new/large-layout
```

Offline preparation requires macOS system `bsdtar`/`gzip`; it defaults to
48 MiB padding (`WENDY_E2E_APPS_PREPARE_LARGE_PADDING_MIB`, 32–256). The new
output must be outside the base and absent. The builder preserves the actual ARM64 HTTP executable and baked version,
combines the scratch filesystem and incompressible padding into **one** OCI
layer, and updates all content hashes, sizes and config diff IDs. A staged
layout is renamed into the new output only after successful construction.
The ordinary CLI encrypts and publishes it; no product behavior is modified.
Preparation itself contacts no Cloud, Docker or device.

`AppsPublishNetworkFixture.swift` runs the normal CLI unchanged and observes
only its owned PID's TCP byte counters with macOS `nettop` in naturally flushed
sample batches. It never intercepts
TLS, copies credentials, changes upload speed or invents a reply. The spec
requires more than 30 seconds of bulk progress on one connection, at least
32 MiB in at least 20 bulk samples, a successful matching publish receipt,
the fetched/hashed manifest and exactly one large image layer. It does not
infer a long transfer from total command time. Native nettop sample timestamps
are used because piped output can be block-buffered.

This observer is a genuine macOS capability requirement. A Linux CLI runner
skips this declaration even if the large layout is configured; it does not
throw a platform error inside the body. The missing layout also gives a fixture
skip. Supplied invalid images, missing observations, timeouts, publish failures
and incorrect digests remain red. The large publish alone has a bounded
300-second command guard; all other command guards remain 180 seconds.
No device, browser, fleet or Docker builder opt-in is needed to run it after
the layout has been prepared.

## Cloud-only fixture inputs

`withCloudApp` with its default `verifyTarget: false` is a pure catalog fixture.
It requires the normal saved account reference (`WENDY_E2E_APPS_ACCOUNT` plus
`WENDY_E2E_SAVED_CONFIG_DIR`), the intended Dev tenant and explicit endpoint,
local POSIX CLI, per-test isolation, `--no-parallel` and `--no-managed-agent`.
Publishing also needs its declared OCI layout or ordinary builder inputs.
**It requires no LAN address, asset UUID, device resource file or device pin.**
No device inventory, port probe, HTTP request or runtime cleanup is performed.
Native selection, certificate validity, tenant/endpoint and an actual public
self-permission/profile read are still checked before creating owned resources.

`withCloudApp(verifyTarget: true)` additionally requires the intended asset UUID.
An authenticated public `GetAsset` verifies that exact asset, organization and
compute-device binding before writes. This still requires no LAN address or
LAN pin. The normal deploy/rotate CLI performs recipient-key verification; a
catalog-reserved device name alone is not treated as enrollment proof. Cloud
catalog cleanup is independently verified and makes no runtime-removal claim.

`withApp` remains the runtime fixture: it requires an approved LAN address,
asset, saved binding and actual signed identity, then checks inventory and
independent HTTP responses. Runtime fixture operations reject Cloud-only
instances before device I/O. The run-level audit must still reconcile every
owned Cloud app and any actual owned runtime after a live batch.

The earlier 69-declaration measured baseline remains separate. Two of its cases
read Cloud rollback history and removal/release retention without waiting for a
device result. Seven additional declarations now cover release/configuration
updates, unsigned interrupted-delivery resume, pending key rotation, digest
refusal/retry, target union, manual canary growth, and scripted
first publication from new/existing projects. These establish their named Cloud
or publication behavior; none replaces the original terminal runtime assertions.
The new-project example derives its app id from a mixed-case directory, builds
the in-tree small scratch HTTP image and verifies an untagged branch@digest
receipt against the actual registry manifest hash.
The remaining added declaration checks a second native operator's rotation
refusal and unchanged Cloud/key state before device acknowledgment. Its strict
permission diagnostic is separate from the original running-device assertion.

Each live case owns a unique app and creates its prerequisites independently.
The core path creates an app and reads its owner/empty catalogs; refuses a
duplicate without changing its name/releases; publishes and verifies release
and encrypted artifact metadata; deploys; compares exact targets, revision,
report/digest/correlation and the real application response; updates release and
configuration; restores earlier content as a new revision; removes, deletes or
detaches and independently observes the corresponding runtime state.

The in-tree `go/cmd/e2e-apps-fixture` adapter uses the existing generated clients,
`cloudsession`, transport/DPoP code and `cloudrequest` signer. It performs public
reads and narrowly scoped fixture operations. Assertions live in Swift. It
accepts no expected responses, assertion JSON, alternate executables or opaque
scripts. Its error output contains only operation, fixed stage and gRPC code, never auth
structs, keys, tokens or raw signed envelopes. Reads follow every page; a small
page size exercises history/membership pagination.

The promotion-intent example independently hashes the actual cached ARM64 OCI
manifest and every layer before source B is edited and compiled. It checks the
CLI's selected-cache receipt and exact immutable published layer descriptors
against A. Publication adds the app-definition config label, so the resulting
manifest digest can legitimately differ; actual registry manifest bytes are
independently hashed and compared with the catalog receipt. The separate full
promotion spec still requires the managed version/configuration response.

Common deployment setup verifies the publish receipt and `GetArtifact`, including
manifest digest and encrypted descriptors. The publication metadata case also
requires the complete app-filtered `ListArtifacts` result. Listing availability
is a publication assertion, rather than a prerequisite for unrelated rollout
assertions. An unavailable listing remains a failed metadata case.

### Acceptance coverage audit

| Original behavior | Concrete evidence / tier |
| --- | --- |
| Creation and duplicate refusal | GetApp, APP owner/member bindings, empty release/deployment lists, preserved project, original name and published release after refusal |
| Publish vs record reference | Catalog tag/digest/defaults/required names; registry manifest hash, encrypted descriptors and complete app-filtered listing; reference-only release has no artifact |
| Running and install-only | Exact resolved membership, imported/stopped state, later start, independent baked version/attempt/configuration and one runtime instance |
| Configuration precedence | Release defaults → file values → explicit overrides in both service view and HTTP response; malformed file/missing required setting leaves no deployment |
| Offline-to-online catch-up | Dedicated Agent stop/start; desired state exists while waiting, then the same revision applies with a fresh report and HTTP response; browser waiting/running row is separately checked |
| Failed rollout | Declared failing image and mixed A-success/B-failure condition, `--wait` nonzero and its own failed-device summary; timeout 124 is rejected; failed desired content stays separate from the working report/response |
| Fleet selection and waves | Three declared pinned devices; private tag/site union deduplicates A/B and leaves C untouched; old revision membership stays fixed, release-only carry-over and targeting edit are compared; operator-controlled canary/production expansion and explicit move |
| Exact lookup and status | Two actual apps named workshop; distinct deployment UUIDs, releases, configuration, exact asset reports and endpoints |
| Update/config-only | Stable deployment UUID, incremented history, effective settings and changed application response; a new report entry is required when the revision changes |
| Rollback / nonexistent revision | Four retained revisions and rollback linkage to 1; unknown revision 9 refuses without changing B, revision or history |
| Resume after partial delivery | Public config-only UpdateDeployment records pending revision 2 without delivering its statements; normal CLI resume delivers it without adding another revision |
| Resume N-confirm / N+1-sign race | **Isolated CLI tier**, using a forwarding GetDeployment barrier after scripted confirmation and before current-key loading/signPending. It must refuse or sign N's original content. This is separate from the live stale expected_revision refusal test. No live timing proof is claimed. |
| Removal during pull | **Isolated Agent tier**, blocked blob callback, terminal removal, durable state reload and no import/start; pure ordering against the reloaded mark refuses an ordinary earlier revision without signed replay. Full delayed delivery and real transport/cache behavior are not established by this tier. |
| Replacement overlap | **Isolated Agent tier**, hold B's start, observe C's accepted revision, release B, require the last applied A configuration after both fail. Synthetic runtime peer; no real-containerd timing claim. |
| Bad delivery data | **Isolated Agent tier**, synthetic signature, revision-zero, manifest, blob and wrap boundaries, plus unsigned target-validator controls. The acceptance wrapper requires all six named subcases. Focused benign manifest/blob and pure target-validator checks are separate partial evidence; the prior working runtime-peer state survives. No signed cross-target delivery is used. |
| Runtime-down removal | Dedicated containerd stop/start; acceptance is not device completion; runtime/endpoint absence is required after recovery |
| Remove/delete/detach visibility | Removed history, retained reusable release, and a dedicated ctr check of owned image-record removal with an unrelated control preserved; deleted catalog/release/deployment reads and inaccessible artifact; detached device-applied direct-run report plus unchanged HTTP state. Browser independently checks rendered removed history, complete catalog absence and Run directly. |
| Pending deletion vs device removal | Stop the dedicated Agent; catalog deletion finishes while the owned app still responds. Reconnect before requiring runtime absence. Browser must still show the reported device app before removal and omit it only afterward. |
| Interrupted delete / restart | Public signed partial delete accepts A's removal, leaves B pending, then CLI finishes with B detached. A stays absent; B retains its response and direct-run report across a full reboot proven by a changed Linux boot id. |
| Promotion | Real local Docker build and cached direct run A; edit the meaningful version assignment to B without rebuilding; promote must still deliver A. Uncached refusal remains local. |
| Rotation | Remove only the owned runtime/image; rotate; compare new wrapped/sealed key IDs, same release/revision, new applied entry and responding app. A distinct authenticated unauthorized operator must receive authorization refusal; owner wrap IDs, revision, entry and runtime remain unchanged. |
| Retention | Actual organization limit refusal; ordinary override/default roundtrip; opt-in natural hourly sweep must remove an eligible unused B while older in-use A and newest control survive, then A must still respond. No administrator sweep trigger. |

## Sample application and OCI layouts

The complete tiny app is in
[main.py](../../.github/ci-tests/apps-deployments/main.py), with its
[Dockerfile](../../.github/ci-tests/apps-deployments/Dockerfile). It uses Python's
standard HTTP server. `version.txt` is baked into each image; deployment env cannot
change the reported version. The response contract is:

```json
{"app":"owned-app-id","attempt":"unique-attempt","version":"1.0.0","unit":"celsius","fileOnly":"default"}
```

Build these layouts later on a machine with Docker/buildx and ARM64 build
support. The base image is the same immutable multiarch digest already used by
`HTTPAppFixture.swift`. Commands below use a fresh output directory and do not
push to a registry or contact a device. Run from the repository root:

```sh
APPS_LAYOUT_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/wendy-apps-layouts.XXXXXX")"
docker buildx build --platform linux/arm64 --provenance=false --sbom=false \
  --build-arg APP_VERSION=1.0.0 \
  --output "type=oci,dest=$APPS_LAYOUT_ROOT/A.tar" \
  .github/ci-tests/apps-deployments
docker buildx build --platform linux/arm64 --provenance=false --sbom=false \
  --build-arg APP_VERSION=2.0.0 \
  --output "type=oci,dest=$APPS_LAYOUT_ROOT/B.tar" \
  .github/ci-tests/apps-deployments
mkdir "$APPS_LAYOUT_ROOT/A" "$APPS_LAYOUT_ROOT/B"
tar -xf "$APPS_LAYOUT_ROOT/A.tar" -C "$APPS_LAYOUT_ROOT/A"
tar -xf "$APPS_LAYOUT_ROOT/B.tar" -C "$APPS_LAYOUT_ROOT/B"
export WENDY_E2E_APPS_LAYOUT_A="$APPS_LAYOUT_ROOT/A"
export WENDY_E2E_APPS_LAYOUT_B="$APPS_LAYOUT_ROOT/B"
```

The failure cases additionally need a layout built with `APP_VERSION=3.0.0`.
That image exits before opening its HTTP listener:

```sh
docker buildx build --platform linux/arm64 --provenance=false --sbom=false \
  --build-arg APP_VERSION=3.0.0 \
  --output "type=oci,dest=$APPS_LAYOUT_ROOT/fail.tar" \
  .github/ci-tests/apps-deployments
mkdir "$APPS_LAYOUT_ROOT/fail"
tar -xf "$APPS_LAYOUT_ROOT/fail.tar" -C "$APPS_LAYOUT_ROOT/fail"
export WENDY_E2E_APPS_LAYOUT_FAIL="$APPS_LAYOUT_ROOT/fail"
```

Retain this source commit, build commands, build logs and layout hashes with the
later run's evidence. No layout has been built here. The published manifest
digest may differ from the input OCI manifest because publish embeds wendy.json.
The fixture parses the actual source receipt:
`Published release <uuid> of <app>: <tag> = sha256:<64 lowercase hex>`.
It accepts that receipt on stdout or readable stderr.

`writeProject` supplies the real source field names: `appId`, `version`,
`language`, `env`, `requiredEnv` and `entitlements`. The host network and HTTP
entitlements expose the allocated port. `E2E_ATTEMPT` exists in env with an empty
default and is required; deploy supplies a unique value. `DISPLAY_UNIT` defaults
to fahrenheit in A and kelvin in B. `FILE_ONLY` has a default and a file override
in the precedence test. All settings are public fixture data.

### Small image for functional runs

The separate [static Go fixture](../../.github/ci-tests/apps-deployments-small/README.md)
builds stripped ARM64 executables in `scratch` for baked versions 1.0.0, 2.0.0
and intentionally failing 3.0.0. It uses the same settings and response contract,
including the declared boot-id condition for mixed-device failure. Its builder
verifies real local HTTP responses, both failure modes, OCI digests and loaded
image equivalence, then removes its verification containers. It uses installed
Go/Docker/Buildx and no fetched Go dependencies or base image.

Select its separately generated A/B/fail paths through the existing layout
inputs for authorized functional runs. Keep the original Python layouts and
large-layer run evidence for the registry upload-timeout regression. Actual
run outcomes, including downstream assertions not reached, belong in separate
attempt reports; fixture verification is not an additional Swift acceptance case.

## Prepare fixtures later

From the repository root, build the
in-tree support programs (these commands compile; they do not run tests):

```sh
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go build -mod=readonly -tags=e2e_apps_fixture \
  -o Build/e2e-apps-fixture ./go/cmd/e2e-apps-fixture
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test -c \
  -o Build/apps-agent-isolation.test ./go/internal/agent/services
GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go test -c \
  -o Build/apps-cli-isolation.test ./go/internal/cli/commands
```

The adapter build tag enables only test-driver Site create/delete and owned unenrolled Asset create resource
mappings in the existing Cloud request signer. The generated Site API requires
signed envelopes; the normal CLI's resource map does not yet contain those
methods. The mappings match Cloud's Site and Asset handlers, retain the normal signer,
validity, leaf registration and transport, and are absent from normal product
builds. They authorize no unsigned fallback. Adapter failures expose a fixed
stage name as well as the operation and code, without printing arbitrary errors.

The isolation runner accepts only four fixed test names in those fixed in-tree
binaries, requires an actual named PASS and rejects skips/no-test output. It
does not accept an environment-supplied helper implementing the action/assertion.
Recompile the binaries from the same source before running this tier.

### Identity and device fixture

Select a named, approved Dev device with matching CLI/Agent builds. The primary
and deployment targets need ARM64 layouts. A fleet control can be x86_64 because
no app is assigned to it. Keep actual endpoint, tenant, asset IDs and addresses
in local run inputs, never in the test source.

For an authorized existing account, set `WENDY_E2E_APPS_ACCOUNT` to its saved
context name and `WENDY_E2E_SAVED_CONFIG_DIR` to its normal config directory.
Select that account through `wendy auth use <context>` before the run. The
harness verifies the current context, endpoint and tenant, keeps work files in
an isolated HOME and points only the CLI's config directory at the normal saved
config. It does not copy credentials. Native credential references remain in
their normal store; ordinary CLI refresh uses the original session and lock.
Do not export private keys, registry keys, DPoP keys or access/refresh tokens.
Restore the previous current context after a serialized batch.

`WENDY_E2E_APPS_DEVICES_PATH` names a public resource file with `asset`, `host`,
`architecture` (`arm64`/`aarch64` or `x86_64`/`amd64`) and a `deviceType`
substring for each approved board. The fixture compares both identity and
reported hardware. Desktop Ubuntu may omit `deviceType`: that path requires
`os=ubuntu`, normalized x86_64 architecture and a signed hostname read through
the existing pinned mTLS client. The expected hostname is the optional public
`hostname` field or the authenticated Cloud asset name. No board-model string
is fabricated for Ubuntu. The test-only
adapter's `pin-approved-devices` operation can complete approved LAN bindings in
the normal config after a read-only authenticated GetAsset check. It refuses
any conflicting Cloud, principal or asset constraint; it exports no credentials.
Supply its `--account`, `--cloud`, `--tenant` and `--devices` arguments explicitly.

The original independently supplied single-session fixture mode is retained;
this helper must not manufacture such a fixture from a saved account. Never
reuse a Prod board, enroll a new board or concurrently refresh copied handles.
Long-sweep runs need a normal session valid for the entire budget.

Before any fixture mutation, the Swift helper privately validates its auth
config with plain guards and sanitized errors (no credential dictionaries in
Testing macros). Through the existing harness it then checks public auth
status, the exact online Cloud selector, and the pinned device's read-only
organization and declared device type/architecture (Pi/ARM64 when no resource file is supplied). Missing, mismatched or expired
identity fails before app creation. Ambient socket, insecure-Cloud and registry
overrides are rejected; the unavailable-registry case supplies a loopback-only
override for that one command.

| Variable | Purpose |
| --- | --- |
| `WENDY_E2E_APPS_DEPLOYMENTS_LOCAL=true` | Local CLI validation tier |
| `WENDY_E2E_APPS_DEPLOYMENTS=true` | Base live Cloud/CLI/device opt-in |
| `WENDY_E2E_APPS_TENANT_UUID` | Expected Dev tenant UUID |
| `WENDY_E2E_APPS_ASSET_UUID` | Expected approved primary ARM64 asset UUID |
| `WENDY_E2E_APPS_CLOUD_GRPC` | Explicit Dev host:443 |
| `WENDY_E2E_DEVICE_ADDRESS` | Exact verified primary LAN hostname/IPv4 |
| `WENDY_E2E_APPS_ACCOUNT` | Explicit existing saved Dev account; normal `auth use` must select it |
| `WENDY_E2E_SAVED_CONFIG_DIR` | Normal config directory for saved-account runs; no credential copy |
| `WENDY_E2E_APPS_DEVICES_PATH` | Public approved asset/host/architecture/device-type resource file |
| `WENDY_E2E_CLI_AUTH_CONFIG_PATH` | Independently supplied single-session fixture in legacy fixture mode |
| `WENDY_E2E_APPS_LAYOUT_A`, `_B`, `_FAIL` | Extracted OCI layout paths on the local CLI host |
| `WENDY_E2E_APPS_LAYOUT_LARGE` | Genuine single-layer upload-duration image; also requires the macOS nettop observer |
| `WENDY_E2E_APPS_LAYOUT_FAIL` (nonempty) | Real failing-start layout prerequisite for four examples; absence gives a fixture skip, supplied invalid input fails setup |
| `WENDY_E2E_APPS_ACCESS=true` | Grant an existing dedicated member; also supply `WENDY_E2E_APPS_MEMBER_EMAIL` and `_MEMBER_ID` |
| `WENDY_E2E_APPS_CATALOG_FIXTURES=true` | Create/delete an owned never-enrolled compute declaration to exercise missing-key refusal |
| `WENDY_E2E_APPS_BUILDER=true` | Real cached direct run/promotion; requires local Docker/buildx |
| `WENDY_E2E_APPS_ROTATE=true` | Creator key-rotation case |
| `WENDY_E2E_APPS_SECOND_OPERATOR=true` | Unauthorized rotation; also supply `WENDY_E2E_APPS_UNAUTHORIZED_ACCOUNT`, a distinct fresh native saved same-tenant identity. The helper validates both public principals, uses standard `registry key show`, and restores the selector. It never copies credentials. |
| `WENDY_E2E_APPS_MEMBER_CONFIG_DIR` | Optional independently signed-in member's normal config directory. Member CLI/API invocations receive this path and their account reference through `env`; owner commands retain `WENDY_E2E_SAVED_CONFIG_DIR`. Equal account aliases in separate directories are allowed only after distinct same-tenant principal verification. Omit this variable to retain the existing single-directory/two-account mode. |
| `WENDY_E2E_APPS_FLEET=true` | Private site/tag/multiple-device cases; also supply `WENDY_E2E_APPS_FLEET_PATH` |
| `WENDY_E2E_APPS_DEDICATED_DEVICE=true` | Ordinary Agent/containerd service stop/start on dedicated targets; requires `WENDY_E2E_APPS_SSH_USER`, known SSH host keys and noninteractive sudo for those service controls |
| `WENDY_E2E_APPS_SYSTEMD_OUTAGE=true` | Alternative Agent-only control through normal authenticated device shell: detect the active supported Agent unit, arm and verify an independent systemd restart at 60 seconds before scheduling its stop, prove mTLS port closure, then verify reconnect, identity, binary hash, service command and unrelated task PIDs. Requires the dedicated-device opt-in, standard mTLS port 50052, Python 3, systemd and ctr. No SSH, override, binary, trust or enrollment change. Other service/reboot/image controls still require their dedicated fixtures. |
| `WENDY_E2E_APPS_REBOOT=true` | Additional full-reboot opt-in; requires noninteractive `systemctl reboot` on the declared dedicated target |
| `WENDY_E2E_APPS_NATURAL_SWEEP=true` | Long-running hourly sweep case; optional `WENDY_E2E_APPS_SWEEP_TIMEOUT_SECONDS` is 3600–10800, default 7500 |
| `WENDY_E2E_APPS_BROWSER=true` | Real DOM tier; needs the browser dependencies/session below |
| `WENDY_E2E_APPS_ISOLATION=true` | Isolated Agent/CLI boundary tier, independent of live Cloud opt-in |
| `WENDY_E2E_APPS_DOCKER_HOST` | Explicit local `unix:///` Docker socket for builder tests; no saved Docker config is copied |
| `WENDY_E2E_APPS_DOCKER_PLUGIN_DIR` | Installed Buildx plugin directory; an empty per-test Docker config references only this public path |

Use the normal runner with `--no-managed-agent --no-parallel --isolation per-test`
and explicit `--device-address`. Python 3 and curl are required on the local
POSIX CLI host, which must directly reach the app's chosen free port. Commands
have a 180-second bound (300 seconds for the declared large upload); ordinary rollout polling uses a 120-second window.
Set the runner's process timeout high enough for the selected tier, especially
the natural sweep; a timeout is a failure, never sweep evidence.

The pending rotation authorization example requires the designated member email
and a registered native key, proves no APP-scoped grant, invokes ordinary rotate,
and compares the owner's full history, revision, targets and key identifiers
without waiting for device apply. Its explicit permission-diagnostic assertion
remains strict: an observed missing-deployment-wrap refusal with unchanged state
does not count as a server authorization rejection or pass that assertion.
The existing running-device variant still requires the independent version and
configuration response before and after the unauthorized attempt.

### Dedicated fleet

The fleet file is ordinary resource data, not expected answers or a script:

```json
[
  {"asset":"<A UUID>","host":"<A pinned hostname>"},
  {"asset":"<B UUID>","host":"<B pinned hostname>"},
  {"asset":"<C UUID>","host":"<C pinned hostname>"}
]
```

A must match the primary fixture. All three identities are verified before
site/tag writes. The adapter creates an owned site and unique app-named tag.
It leases only assets it changes; C is never relabeled or assigned. Every
intent is recorded before the update. Lease writes use a same-directory temp
file, fsync, atomic rename and directory fsync. Preparation failure enters
cleanup. Cleanup reads current state, removes only its unique tag, restores a
site only while it still equals the fixture site, preserves unrelated tag/site
edits, records progress atomically and tolerates an already deleted owned site.
The lease keeps both site UUID and original name: Asset updates use names,
while Site APIs and membership reads use UUIDs. Before/after snapshots cover
all three assets and control C inventory even when the main body fails.
A partial cleanup is retryable. Unexpected members in the owned site prevent
its deletion and retain the lease for inspection.

### Real browser

The browser adapter is
`.github/ci-tests/apps-deployments/browser/observe-dom.mjs`, using the pinned
`playwright` dependency from the adjacent package.json. Playwright and its
Chromium runtime are a **runtime preparation dependency**, not installed or
launched here. Install that fixture package normally before opting in.

Launch a separate local Chromium profile with CDP enabled, sign into the
expected Dev organization normally, and set:

- `WENDY_E2E_APPS_BROWSER_CDP` to its loopback CDP URL.
- `WENDY_E2E_APPS_CONSOLE_URL` to the expected HTTPS `*.dev.wendy.sh` origin.

The adapter navigates real app/deployment/device pages in that authenticated
context. It does not inject auth/state, mock routes, call backing RPCs as UI
proof, or use prerecorded DOM. It observes loaded landmarks, exact asset links,
rows, lifecycle-panel definitions and rendered history; polls post-change state
with a 90-second bound; and records screenshots in the test sandbox. It refuses
sign-in redirects, rendered errors, loading states or incomplete catalog pages
before any absence assertion. A loaded real Apps-list preflight runs before
project/resource creation whenever the browser tier is enabled. DOM snapshots
include their observation UTC time for correlation with a bounded outage.
The retention assertion is exactly the Tagged
releases definition in the Lifecycle policy panel, excluding plan-limit text.
Auth redirects produce an actionable origin/path-only sign-in diagnostic. All probe failures use fixed printable text without raw Playwright messages/stacks or OAuth query parameters, preserving JUnit serialization. The pre-existing browser is disconnected, not terminated.

## Honest technical limits

Build success establishes type/link correctness,
not environment readiness or passing behavior. Fresh Dev auth, approved devices,
Docker, the dedicated browser and the relevant privileges remain run
prerequisites; supplying an opaque shell helper is never a substitute.

The four isolation cases use synthetic peers around production Agent/CLI code.
They provide finite deterministic barrier/negative checks. Target validation uses an unsigned own-target control and a value differing only in device identifier; terminal-removal ordering uses the reloaded mark and an ordinary earlier revision without signed replay. These layer checks are not proof of end-to-end cross-target or delayed-delivery handling, live
registry transport corruption, real containerd replacement timing or the Cloud
relay's refusal behavior. The actual resume signing race has its own isolated
case; the separate public stale-update assertion is not counted as that race.
Controlled tampering of real services is not part of this suite.

The mixed two-device `deploy --wait` case uses a benign in-tree application
failure condition, not a service fault or mocked result. It reads public Linux
boot ids over the declared targets' normal SSH connection, supplies B's id as
`E2E_FAIL_ON_BOOT_ID`, and verifies that A runs while B reports failure. The
same image/configuration reaches both devices. Build the layouts from this
source so the declared failure condition is present.

The dedicated image-record case additionally reads `ctr` over ordinary SSH,
using the Agent's actual `default` namespace and `/run/containerd/containerd.sock`.
The expected image name is returned by `services.ReleaseImageName`, not guessed
from terminal output. It proves the owned imported image record exists before
removal, disappears afterward, and preserves a separately deployed responding
control plus every unrelated baseline image record. The SSH fixture needs
noninteractive sudo for that read-only `ctr images list --quiet` command.

Image-record removal does not establish physical content-blob garbage
collection. Physical GCS orphan deletion is likewise not asserted; the natural
sweep case observes actual catalog release deletion and in-use retention, not
bucket contents. These are separate from runtime and image-record assertions.

Cleanup uses the unique owned app id, public release receipts and fleet lease.
It separately reports cleanup errors while preserving the original failure,
cleans surviving direct runs on deployment targets A/B while leaving control C untouched, compares unrelated
primary inventory, and never resets/re-enrolls a device or prunes shared caches.
Failed cleanup retains an exact app/asset or membership receipt. Do not reuse a
failed sandbox until its pending removal/detach and any retained fleet lease
are reconciled. Evidence excludes private keys, tokens, refresh handles, real
secrets and raw signed envelopes.

The source audit used the control instructions, operator acceptance/reference
cases, Dev findings, WendyOS instructions, harness README/examples, generated
client contracts, CLI/Agent sources and the pinned Console DOM/Lifecycle source.
The original offline verification completed on these sources: the Swift test target built
with `swift build --build-tests` using only cached dependencies and
`GIT_ALLOW_PROTOCOL=file`; the adapter built with `GOPROXY=off GOSUMDB=off`;
both Go isolation packages compiled with `go test -c`; browser JavaScript passed
`node --check`; Python parsed with `ast.parse`; Go code was gofmt-formatted and
Swift formatting was scoped to these test files through the repository's make
target. `git diff --check` passed. That original validation executed no test binary; later authorized run outcomes are separate evidence.
Go links emitted only the duplicate `-lobjc` warning.

Product behavior,
production workflows and the parked English-to-Swift experiment are unchanged.
Fuzzy IDs, deployment/IaC files and automatic rollout/health gates remain design
ideas rather than asserted requirements.
