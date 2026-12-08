# Run the suite and find CI

Guides refreshed December 5, 2026. Start at [HANDOVER.md](HANDOVER.md). The commands in the first block ran successfully on macOS 27 arm64, Swift 6.4.2, from documentation base `fdee4a08d`. They build the real CLI and select only two local, unauthenticated info specs. No Agent or device is started. Prerequisites are Go from `go/go.mod`, Swift from the package, Node.js 22/npm for the embedded UI, and on Linux the libusb development package and pkg-config. See [the full README](README.md) for all runner flags and platform prerequisites.

From the repository root:

```bash
cd swift
env -i HOME="$HOME" PATH="$PATH" \
  WENDY_NO_UPDATE_CHECK=1 WENDY_ANALYTICS=false \
  bash Scripts/E2ETest.sh --no-managed-agent --cli-auth-config /dev/null \
    --output-dir ../Build/handover-smoke \
    --filter 'prints CLI and system information' \
    --filter 'prints JSON info for automation'
```

Result: 2 passed, 0 skipped, 0 failed. Both specs use the real `CLIAndAgentScenario` and CLI, require no credentials and make no device/Cloud calls. This command is a local smoke check, not full E2E or hardware qualification. The empty environment avoids recording inherited secrets. Keep `/dev/null` only for this unauthenticated selection; it is not an authenticated fixture.

The attempt is under `Build/handover-smoke/swift-e2e-tests.local0000.local.0001/`. Native `test-results.xml` supplies executed, failed and skipped outcomes; per-test `recording.md` and `test.json` describe scenario observations. A test without a recording still has an xUnit outcome. The ready known-issue PR adds `known-issues.json`; use its matching tooling when reading those attempts.

To aggregate and render this local attempt without the optional AI/GitHub/Slack analysis stage (also tested here, from `swift/`):

```bash
swift run --package-path WendyE2ETests swift-e2e-testing aggregate \
  --package-dir WendyE2ETests --output-dir ../Build/handover-report \
  ../Build/handover-smoke/swift-e2e-tests.local0000.local.0001
swift run --package-path WendyE2ETests swift-e2e-testing report \
  --package-dir WendyE2ETests \
  --run-dir ../Build/handover-report/swift-e2e-tests.local0000
```

The HTML report is `Build/handover-report/swift-e2e-tests.local0000/index.html`.

[WendyOS #3241 — test(e2e): land independent app refusals and native outcome reporting](https://github.com/wendylabsinc/WendyOS/pull/3241) is an independent main-based PR, now ready, at `03c4ab4983f4b86695d0e574eedadc5f3bfd2595`, extracted from the still-open Apps and coverage/reporting drafts. Its [native outcome join](https://github.com/wendylabsinc/WendyOS/blob/03c4ab4983f4b86695d0e574eedadc5f3bfd2595/swift/WendyE2ETests/Sources/SwiftE2ETestingCLI/RunTestResults.swift) retains results without recordings, joins filtered retries and preserves dotted target names and legacy recording identities; unidentified observations remain unknown. Published local validation: 11 real CLI Apps refusal specs, 66 CLI tests including 12 focused reporting tests, and rerendering of 1,017 archived Ubuntu outcomes. No credentials, managed Agent, device or Cloud journey was needed for the refusal selection. Hosted checks passed; this extraction adds neither file-retirement credit nor a coverage measurement.

For other selections, start with the source and fixture contract at the exact PR head. Do not select the whole suite on a shared Mac. `make e2e-test` is the general local wrapper, but many tests expect an Agent; a filtered smoke pass does not qualify that full command. Use an isolated disposable Linux host for managed Agent or coverage selections. Coverage is opt-in (`--coverage`), sequential, scoped by scenario intervals, and incompatible with `--parallel`; failed or incomplete counter exports are not passing evidence.

| Work | Published source / fixture contract | What remains to supply |
|---|---|---|
| Core scenarios and process support | [shared harness README](https://github.com/wendylabsinc/WendyOS/blob/21b84dca10ad3ec8584fd154d896a0ef6f25e1be/swift/WendyE2ETests/README.md) | Explicit selection, isolated outputs and actual domain fixture. |
| Cache preflight on a separate CLI host | [current reporting/cache guide](https://github.com/wendylabsinc/WendyOS/blob/9b6429aab38f9adc76715021843888ab871ac3fe/swift/WendyE2ETests/README.md) | Bash cache prefers an adjacent CLI-side pair, then privately delivers the runner pair on matching Darwin/Linux OS and architecture. Mac-to-Linux SSH is qualified with a target-native pair in the writable CLI-side bin directory (links to a provisioned fixture pair work); unprovisioned mismatched hosts use Python. Target ABI and authenticated LAN cold/warm proof remain separate requirements. |
| Apps, builds, attach and MCP | [app workflow suite](https://github.com/wendylabsinc/WendyOS/blob/0377c9ea883f1a55c808dc6b89d3c0c4d7b32f7f/swift/WendyE2ETests/README.md) | Docker/Buildx or private containerd as the selected spec requires; owned runtime, payloads and independent HTTP observations. |
| Device/network/simulator | [device workflow suite](https://github.com/wendylabsinc/WendyOS/blob/163e32d05e90995f488f1a416f180487f38c9dce/swift/WendyE2ETests/README.md) | Actual reserved device, issued-identity/retirement path, private network/radio or simulator fixtures, depending on selection. |
| Media, ROS and local assistant | [media workflow suite](https://github.com/wendylabsinc/WendyOS/blob/40e34ac374095e59b008680d32dd29726490f187/swift/WendyE2ETests/README.md) | Actual camera/audio/ROS/model inputs, independent decoded observations and exact cleanup. |
| Auth Modes | [AuthModesCoverage.json](https://github.com/wendylabsinc/WendyOS/blob/c2a3e4da0c0df551001b5eff3ee63762c3c72164/swift/WendyE2ETests/AuthModesCoverage.json) | Guard observes provisioned loopback PID/mnt/net/UTS; A30 requires private /config; Closed seed consumption is qualified on Linux. Standalone Linux A20 discovery is qualified; A01/A27 sudo is qualified only for the isolated invoking-user/profile on Ubuntu; live named TXT, Cloud, USB and other sudo platforms remain separate. Eight static live-fixture callers serving nine selectors are excluded from wipe-compliant readiness; see the Auth inventory. |
| Apps & Deployments | [AppsDeploymentsDraft.md](https://github.com/wendylabsinc/WendyOS/blob/586b14b03d620a2e7d4f40afc2292396df5d043e/swift/WendyE2ETests/AppsDeploymentsDraft.md#swift-port-inventory) | Signed Cloud/registry access and scoped restoration, actual workload and fleet/device or browser fixture as selected. |

These pointers intentionally use immutable PR blobs: the draft-only guides and fixtures are absent from this documentation PR's main base. Source paths and APIs in later slices can differ; follow the live PR from the entry page and record the actual tested head. Never turn a missing fixture into an invented pass or use a product fix from another branch as baseline credit.

## Actual fixture-forwarding regression

The reporting owner ran this from the repository root at `99c487ad9774e23fad660e43fc5b3bc5346b9a86`:

```bash
swift test --package-path swift/WendyE2ETests \
  --filter 'actual four product fixture sanitizers'
```

[The published regression](https://github.com/wendylabsinc/WendyOS/blob/99c487ad9774e23fad660e43fc5b3bc5346b9a86/swift/WendyE2ETests/Tests/SwiftE2ETestingCLITests/GoCoverageTests.swift#L322) runs all four actual fixture calls in disabled/enabled modes against isolated Go samples. Its eight sample executions verify output and native-counter forwarding; they add no product statement coverage or hardware/remote-host qualification. This docs update checked the source/filter and did not rerun those controls.

At app head `c1da9269f7e4150294322e09ab73251a1e731915`, [the separate real-product control](https://github.com/wendylabsinc/WendyOS/blob/c1da9269f7e4150294322e09ab73251a1e731915/swift/WendyE2ETests/Tests/WendyE2ETests/FirstAppWorkspaceControlTests.swift#L32) qualified local FirstApp and optimizer launches using a coverage-built Wendy CLI, with disabled/enabled native-counter checks on macOS and Ubuntu. Its CLI-binary prerequisite differs from the isolated Go sample test above. The [workspace inventory](HANDOVER-E2E-INVENTORY.md#published-local-firstapp-workspace-operations--december-4) preserves the separate packaging prerequisite and remote/Windows fallback limits.

The [SSH delivery qualification](HANDOVER-E2E-INVENTORY.md#published-bash-cache-delivery-over-ssh--december-5) applies to Bash cache preflight only. Other limited-auth, PowerShell and configuration-copy consumers retain their separate placement/validation rules.

The [limited-auth CLI-side API](https://github.com/wendylabsinc/WendyOS/blob/9b6429aab38f9adc76715021843888ab871ac3fe/swift/WendyE2ETests/README.md#L485) accepts `_limited-auth SOURCE` or `_limited-auth SOURCE DESTINATION` on the original CLI machine/user before HOME changes. Provisioned POSIX admission, direct preflight and scenario copying now consume it; authenticated cache success remains unqualified. Follow the [API/propagation limits](HANDOVER-E2E-INVENTORY.md#published-limited-auth-validationcopy-api--december-4); Windows and unqualified deployments retain their prior backend.

The [cross-OS placement receipt](HANDOVER-E2E-INVENTORY.md#published-macos-coordinator-with-linux-cli--december-5) qualifies Darwin arm64 to Ubuntu aarch64 with target-native tools; it adds no launcher dependency.

The [cache selection boundary](HANDOVER-E2E-INVENTORY.md#published-cli-side-cache-command-selection--december-5) requires the requested command/profile mode and sibling startup on the CLI machine. Incompatible pairs use the original fallback; a selected native refusal remains final.

## Cache delivery regression command

With `WENDY_E2E_CACHE_TEST_CLI` and `WENDY_E2E_CACHE_TEST_SERVER` set to the real built binaries, the reporting owner ran this from the repository root on macOS and Ubuntu, with **18/18** on each:

```bash
swift test --package-path swift/WendyE2ETests --disable-automatic-resolution --filter DeviceCachePreflightTests
```

The [static-pair scope](HANDOVER-E2E-INVENTORY.md#published-linux-static-swift-cache-pair--december-5) retains target ABI/architecture limits and the pending live Dev LAN proof. This docs update validates the command from source/receipt without rerunning the fixture.

## CI pointers

- [Swift E2E Tests workflow](../../.github/workflows/swift-e2e-tests.yml): active local Ubuntu 24.04 route, nightly at 03:17 UTC plus reusable/manual entry points. Direct nightly/manual E2E runs collect coverage; reusable Build/release calls do not. Local Mac is disabled and physical/Windows/remote routes remain paused.
- [Swift E2E run action](../../.github/actions/swift-e2e-run/action.yml): toolchain/setup, managed CLI/Agent execution, raw artifacts and aggregation/report handoff.
- [Build workflow](../../.github/workflows/build.yml): caller of the reusable workflow. This docs PR runs its normal automatic checks; no workflow dispatch is needed.
- [E2E runner](../Scripts/E2ETest.sh) and [Make targets](../Makefile): local entry points. `make e2e-analyze` includes optional review/reporting integrations; prefer explicit aggregate/report commands when only local rendering is intended.

The OS-matrix draft documents future Ubuntu 26.04, macOS 27 and Windows 11 targets; it has not activated them. The timing-experiment draft preserves an unrun same-VM comparison; its diagnostic workflow differs from the current reusable entry point.

## CI selection example — inputs validated, not dispatched

From any authenticated checkout, this selects the published E2E stack branch and two local CLI specs:

```bash
gh workflow run swift-e2e-tests.yml --repo wendylabsinc/WendyOS \
  --ref kb.e2e.43 \
  -f tests='prints CLI and system information,prints JSON info for automation' \
  -f target_group=local -f quiet=true
```

The workflow declares `tests` as comma-separated SwiftPM filters, accepts `target_group=local`, and defines `quiet` to skip AI review, GitHub comments and Slack notifications. The run action validates and forwards the filters. The active local route runs on an isolated hosted Ubuntu runner with its managed Agent; direct manual E2E runs collect coverage even for this small selection. This example was checked against the workflow and action source and was not dispatched during the docs handover.

The [remaining CI bootstrap/automation inventory](HANDOVER-E2E-INVENTORY.md#ci-bootstrap-and-automation--separate-remaining-scope) distinguishes the pre-Swift host-setup reporter and 13 workflow controls from product E2E scenarios. The last integrated media/Device checkpoint is [2a8bc6d95](https://github.com/wendylabsinc/WendyOS/commit/2a8bc6d95b984ec7af9dfe0c3451d167842faf68): parent `69076d619` merged without conflict, retiring the 117-line lifecycle check driver; 33 macOS tests across ten suites and six scheduled hosted checks passed, with five conditional skips. The current Media draft head `40e34ac37` fixes process-launch references and adds the dedicated process binary to CI; 21 focused tests and seven UID 501 CLI probes passed. GitHub has no checks on that head, and Linux `media-regressions` remains required for kernel/OCI acceptance; no privileged jobs were dispatched.

The [cache/launcher checkpoint](HANDOVER-E2E-INVENTORY.md#published-reporting-cache-and-launcher-controls--december-4) preserves the active Python preparer. [Controlled split-host transport](HANDOVER-E2E-INVENTORY.md#published-split-host-cache-transport--december-4) passed on isolated macOS SSH; authenticated cold/warm target proof and other-host runtime compatibility remain outstanding. [Legacy opt-in deploy checks](HANDOVER-E2E-INVENTORY.md#legacy-deploy-completion-versus-app-verdict--december-4) do not by themselves prove the app verdict; the release gate checks that separately.
