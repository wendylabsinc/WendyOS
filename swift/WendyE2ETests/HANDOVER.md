# Swift E2E handover

December 7, 2026 · Documentation base [`fdee4a08d`](https://github.com/wendylabsinc/WendyOS/commit/fdee4a08d). Start with [running locally or in CI](HANDOVER-RUNNING.md), [suite APIs and authoring](README.md), and [filed defects from all three lanes](HANDOVER-BUGS.md).

The harness runs real CLI and Agent processes through `CLIAndAgentScenario`: Swift specs, reusable fixtures, native xUnit outcomes and per-scenario recordings. Scenarios cover build/deploy/MCP, device/network/recovery, media/ROS/assistant, Auth Modes and Apps & Deployments; many live cases still need dedicated fixtures.

Measured December 2: **45,991 / 187,411 = 24.5402%**, from passing-scenario Go statements at frozen main `6fe9ddce8`, shared code counted once and bootstrap, failed, known-issue and historical hits excluded; later ports did not remeasure it.

Known defects retain their intended assertion under strict `withKnownIssue`: unexpected passes and unrelated failures remain failures, while missing fixtures skip.

Open PRs (status checked December 7; links track live updates):

- [WendyOS #3227 — test(e2e): add owned POSIX process and PTY support](https://github.com/wendylabsinc/WendyOS/pull/3227) — draft, harness foundation.
- [WendyOS #3228 — test(e2e): reconcile native coverage and report unrecorded test outcomes](https://github.com/wendylabsinc/WendyOS/pull/3228) — draft, coverage/reporting; cross-OS cache placement qualified, authenticated LAN pending.
- [WendyOS #3229 — test(e2e): verify app builds, deployment recovery and MCP workflows](https://github.com/wendylabsinc/WendyOS/pull/3229) — draft, app workflows; tutorial reds retained.
- [WendyOS #3230 — test(e2e): verify device access, recovery and network workflows](https://github.com/wendylabsinc/WendyOS/pull/3230) — draft, device workflows; signed Dev enrollment unqualified.
- [WendyOS #3231 — test(e2e): verify media, ROS and local assistant workflows](https://github.com/wendylabsinc/WendyOS/pull/3231) — draft at `40e34ac37`; 21 focused tests and seven UID 501 CLI probes passed. Zero hosted checks yet; Linux media-regressions remains required for kernel/OCI acceptance, with no privileged dispatch.
- [WendyOS #3072 — test: add Apps and Deployments operator acceptance specs](https://github.com/wendylabsinc/WendyOS/pull/3072) — draft; head `586b14b03`, final CI 7 pass / 5 optional skips; original/native large-layout controls are the same two cases, and the earlier unreserved pass remains excluded.
- [WendyOS #3112 — test(e2e): add executable Auth Modes acceptance coverage](https://github.com/wendylabsinc/WendyOS/pull/3112) — draft, Auth; eight live sites remain outside wipe-compliant readiness.
- [WendyOS #3190 — Run E2E defect specs by default and report known issues separately](https://github.com/wendylabsinc/WendyOS/pull/3190) — ready.
- [WendyOS #3241 — test(e2e): land independent app refusals and native outcome reporting](https://github.com/wendylabsinc/WendyOS/pull/3241) — ready, independent extraction.
- [WendyOS #3256 — test(e2e): validate Swift CLI suite on Windows](https://github.com/wendylabsinc/WendyOS/pull/3256) — draft; hosted Windows CLI and focused controls passed.

File-by-file maps: [E2E](HANDOVER-E2E-INVENTORY.md), [Auth](HANDOVER-AUTH-INVENTORY.md), [Apps](HANDOVER-APPS-INVENTORY.md), and the [planned portable rig](HANDOVER-RIG.md). The **approximately 15,000 non-Swift lines** figure is a planning estimate from dated, mixed harness/workload inventories, not a port denominator; exact counts, dates and fixtures live in the appendices. Closed supporting records: [#3119 — ci(e2e): refresh intended OS matrix versions](https://github.com/wendylabsinc/WendyOS/pull/3119) records the intended OS matrix update; [#3121 — Archive the same-VM Swift E2E coverage timing experiment](https://github.com/wendylabsinc/WendyOS/pull/3121) preserves the unrun same-VM diagnostic proposal and points to a separate local benchmark. The rig is a planned three-host × four-target bench; its twelve physical routes remain unqualified. Maintain remaining inventory through December 7 at 18:00 Europe/Berlin in these same drafts.
