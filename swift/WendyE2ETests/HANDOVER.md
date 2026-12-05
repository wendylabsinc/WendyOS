# Swift E2E handover

December 5, 2026 · documentation base `fdee4a08d`. [Run locally or in CI](HANDOVER-RUNNING.md) · [suite APIs and authoring](README.md) · [filed defects from all three lanes](HANDOVER-BUGS.md).

The harness runs real CLI/Agent processes through `CLIAndAgentScenario`: one Swift spec per user-visible promise, decisive actions/observations in the body, reusable mechanics in fixtures, native xUnit outcomes and per-scenario recordings. Scenarios span authoring/build/deploy/MCP, device/network/recovery, media/ROS/assistant, Auth Modes and Apps & Deployments. Many live cases still need explicit fixtures.

**Measured December 2: 45,991 / 187,411 = 24.5402%**, frozen product main `6fe9ddce85c8dc5b6d2e866c3aa7685e3e2d338e`: passing-scenario Go statement union, with shared code counted once and bootstrap/failed/known-issue/historical hits excluded; later port runs did not remeasure it.

Known defects retain the intended assertion under narrow, strict `withKnownIssue`: an unexpected pass fails, unrelated failures stay failures, and missing fixtures skip.

Open PRs (status checked December 5; links track later changes):

- [WendyOS #3227 — test(e2e): add owned POSIX process and PTY support](https://github.com/wendylabsinc/WendyOS/pull/3227) — draft, process/PTY foundation.
- [WendyOS #3228 — test(e2e): reconcile native coverage and report unrecorded test outcomes](https://github.com/wendylabsinc/WendyOS/pull/3228) — draft, coverage/reporting; cross-OS cache placement qualified; LAN positive pending.
- [WendyOS #3229 — test(e2e): verify app builds, deployment recovery and MCP workflows](https://github.com/wendylabsinc/WendyOS/pull/3229) — draft, app workflows; SSH authoring qualified; tutorial reds retained.
- [WendyOS #3230 — test(e2e): verify device access, recovery and network workflows](https://github.com/wendylabsinc/WendyOS/pull/3230) — draft, device workflows; simulator and hwsim Wi-Fi qualified, signed Dev enrollment unqualified; host/offline and stopped/removed app-network observations are Swift-owned, while the Python preflight and live containerd validation remain.
- [WendyOS #3231 — test(e2e): verify media, ROS and local assistant workflows](https://github.com/wendylabsinc/WendyOS/pull/3231) — draft, media; DHCP lifecycle qualified; CIDR known issue; outer failure retained.
- [WendyOS #3072 — test: add Apps and Deployments operator acceptance specs](https://github.com/wendylabsinc/WendyOS/pull/3072) — draft, Apps acceptance; latest [project controls](https://github.com/wendylabsinc/WendyOS/commit/041dd4f6d104171b03a7bf85e8cc379fac0b6b71) retire nine host shell callsites and passed 16/16 macOS controls; hosted checks are still running. The [isolated-binary launcher](https://github.com/wendylabsinc/WendyOS/commit/6fd4f1880b74e7d6bd6ba265a54da2ad9f946481) retires one shell callsite (9/9), and the [auth-status correction](https://github.com/wendylabsinc/WendyOS/commit/0b80ebb5f3a06cb33507cfc4930eb8b7be997b4c) passed 13/13. OCI test cleanup leaves `AppsOCIFixtureTests.swift` shell-free (14 controls + one optional skip; hosted CI 7/5). Across gzip/OCI/isolation/project, 26 shell sites retired; no Python/Go transport or live/Linux parity claimed.
- [WendyOS #3112 — test(e2e): add executable Auth Modes acceptance coverage](https://github.com/wendylabsinc/WendyOS/pull/3112) — draft, Auth; stream qualified; checks passed; eight live sites excluded.
- [WendyOS #3190 — Run E2E defect specs by default and report known issues separately](https://github.com/wendylabsinc/WendyOS/pull/3190) — ready; OTA regression assertions retained after marker removal.
- [WendyOS #3241 — test(e2e): land independent app refusals and native outcome reporting](https://github.com/wendylabsinc/WendyOS/pull/3241) — ready, independent main-based extraction.

File-by-file maps: [E2E](HANDOVER-E2E-INVENTORY.md), [Auth](HANDOVER-AUTH-INVENTORY.md), [Apps](HANDOVER-APPS-INVENTORY.md). **Approximately 15,000 non-Swift lines** is a planning figure from dated, mixed harness/workload inventories with shared dependencies and retained code, not a port denominator. Exact counts, bases and remaining fixtures live in the appendices. The E2E inventory pins the accepted December 3 slice and its 87 Ubuntu passes. Stop porting December 7 at 18:00 Europe/Berlin (17:00 UTC) and maintain remaining inventory and later slices through the same PRs.

Supporting drafts: [WendyOS #3119 — ci(e2e): refresh intended OS matrix versions](https://github.com/wendylabsinc/WendyOS/pull/3119) (intended OS matrix) and [WendyOS #3121 — Archive the same-VM Swift E2E coverage timing experiment](https://github.com/wendylabsinc/WendyOS/pull/3121) (preserved unrun timing experiment). The [portable rig](HANDOVER-RIG.md) is a planned three-host × four-target bench; all twelve physical routes await qualification.
