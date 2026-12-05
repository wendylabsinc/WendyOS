# Filed defect index

Initial tracker titles and states checked December 4, 2026; later additions note their own check date. A filed defect is not necessarily still open, and tracker Done does not prove a spec ran against a fixed binary. The E2E list was checked against the historical CLI coverage record, campaign creation/readback receipts and WIP histories, rather than only the current short checkpoint. Auth and Apps attribution follows their verified lane lists. Reproduced-only observations and spec stubs are excluded.

## E2E — filed after reproduction

| Issue | Tracker state |
|---|---|
| [WDY-4296 — wendy init overwrites existing Swift source when Package.swift is missing](https://linear.app/wendylabsinc/issue/WDY-4296/wendy-init-overwrites-existing-swift-source-when-packageswift-is) | Backlog |
| [WDY-4297 — wendy cache list reports an unreadable populated build cache as empty](https://linear.app/wendylabsinc/issue/WDY-4297/wendy-cache-list-reports-an-unreadable-populated-build-cache-as-empty) | Backlog |
| [WDY-4298 — wendy os cache clear cannot remove readable read-only flashpack contents](https://linear.app/wendylabsinc/issue/WDY-4298/wendy-os-cache-clear-cannot-remove-readable-read-only-flashpack) | Backlog |
| [WDY-4299 — wendy auth default --clear silently reselects an account from legacy defaults](https://linear.app/wendylabsinc/issue/WDY-4299/wendy-auth-default-clear-silently-reselects-an-account-from-legacy) | Backlog |
| [WDY-4407 — CLI device info loses enrolled organization over Cloud relay](https://linear.app/wendylabsinc/issue/WDY-4407/cli-device-info-loses-enrolled-organization-over-cloud-relay) | Backlog |
| [WDY-4441 — Swift E2E report loses known outcomes for tests without recordings](https://linear.app/wendylabsinc/issue/WDY-4441/swift-e2e-report-loses-known-outcomes-for-tests-without-recordings) | Backlog |
| [WDY-4442 — MCP project_validate rejects Linux projects on Ubuntu Agents](https://linear.app/wendylabsinc/issue/WDY-4442/mcp-project-validate-rejects-linux-projects-on-ubuntu-agents) | Done |
| [WDY-4443 — MCP log collection intermittently fails at its ten-second limit](https://linear.app/wendylabsinc/issue/WDY-4443/mcp-log-collection-intermittently-fails-at-its-ten-second-limit) | Done |
| [WDY-4444 — Swift E2E timeout leaves test commands running on macOS and Linux](https://linear.app/wendylabsinc/issue/WDY-4444/swift-e2e-timeout-leaves-test-commands-running-on-macos-and-linux) | Backlog |
| [WDY-4445 — Shared-IPC startup separates the ROS 2 talker and listener network namespaces](https://linear.app/wendylabsinc/issue/WDY-4445/shared-ipc-startup-separates-the-ros-2-talker-and-listener-network) | In Review |
| [WDY-4447 — Native image assembly drops Stagefile healthcheck metadata](https://linear.app/wendylabsinc/issue/WDY-4447/native-image-assembly-drops-stagefile-healthcheck-metadata) | Done |
| [WDY-4448 — Agent ignores image USER and starts the non-root Stagefile example as root](https://linear.app/wendylabsinc/issue/WDY-4448/agent-ignores-image-user-and-starts-the-non-root-stagefile-example-as) | In Review |
| [WDY-4452 — Isolated Compose services cannot resolve sibling service names](https://linear.app/wendylabsinc/issue/WDY-4452/isolated-compose-services-cannot-resolve-sibling-service-names) | In Review |
| [WDY-4455 — E2E recorder rejects a multiline test declaration and mistakes its nested helper for the test](https://linear.app/wendylabsinc/issue/WDY-4455/e2e-recorder-rejects-a-multiline-test-declaration-and-mistakes-its) | Backlog |
| [WDY-4456 — Stopping a ROS bag recording with Ctrl-C reports EOF despite a valid finalized bag](https://linear.app/wendylabsinc/issue/WDY-4456/stopping-a-ros-bag-recording-with-ctrl-c-reports-eof-despite-a-valid) | Backlog |
| [WDY-4457 — Stagefile recipe edits fail after a successful native source rebuild](https://linear.app/wendylabsinc/issue/WDY-4457/stagefile-recipe-edits-fail-after-a-successful-native-source-rebuild) | Backlog |
| [WDY-4458 — Native E2E coverage artifacts retain CLI password arguments](https://linear.app/wendylabsinc/issue/WDY-4458/native-e2e-coverage-artifacts-retain-cli-password-arguments) | Backlog |
| [WDY-4471 — Compose app inventory ignores the version in companion wendy.json](https://linear.app/wendylabsinc/issue/WDY-4471/compose-app-inventory-ignores-the-version-in-companion-wendyjson) | Backlog |
| [WDY-4472 — Wendy Lite simulator crashes repeatedly while device info waits for TLS](https://linear.app/wendylabsinc/issue/WDY-4472/wendy-lite-simulator-crashes-repeatedly-while-device-info-waits-for) | Backlog |
| [WDY-4490 — Swift GPU E2E reports a pass when the workload never ran and selects the wrong CUDA fixture](https://linear.app/wendylabsinc/issue/WDY-4490/swift-gpu-e2e-reports-a-pass-when-the-workload-never-ran-and-selects) | Backlog |
| [WDY-4491 — Swift E2E workspace comparison misses a change to a symlink target](https://linear.app/wendylabsinc/issue/WDY-4491/swift-e2e-workspace-comparison-misses-a-change-to-a-symlink-target) | Backlog |
| [WDY-4492 — Stable CLI hardware gate omits four registered integration tests](https://linear.app/wendylabsinc/issue/WDY-4492/stable-cli-hardware-gate-omits-four-registered-integration-tests) | Backlog |
| [WDY-4493 — Camera DHCP status omits the IPv4 prefix length from JSON](https://linear.app/wendylabsinc/issue/WDY-4493/camera-dhcp-status-omits-the-ipv4-prefix-length-from-json) | Backlog |
| [WDY-4496 — Offline LAN E2E test counts direct device TLS probes as Cloud contacts](https://linear.app/wendylabsinc/issue/WDY-4496/offline-lan-e2e-test-counts-direct-device-tls-probes-as-cloud-contacts) | Backlog |
| [WDY-4497 — Offline LAN selector control reports success when its Swift test filter matches nothing](https://linear.app/wendylabsinc/issue/WDY-4497/offline-lan-selector-control-reports-success-when-its-swift-test) | Backlog |

The DHCP JSON defect was filed by E2E; its title and Backlog state were verified December 5. The original public CIDR comparison reached CLI address versus kernel address/prefix and failed. The published regression now recognizes only the exact bare-address singleton under a strict marker; native packet agreement and the marker do not resolve the defect.

The GPU finding is a harness defect reproduced by two independent suite/gate replays: a failed identity/capability probe can report a pass without running the workload, and AMD/Thor fixture selection differs. An independent replay confirmed one false pass on main. These are replay results, not hardware qualification.

The Stable gate finding concerns selection: the default forwards 29 of 33 registered names, omitting three Compose fixtures and host-sensor-loopback, while explicit requests work. This is gate evidence, not 29 hardware passes or a coverage measurement.

The two offline-LAN issues were filed after independent loopback reproductions; exact titles and Backlog states were checked December 5. Direct device TLS probes can be misclassified as Cloud contacts, and an empty Swift selection can still produce a successful wrapper verdict. Product behavior is unaffected by these findings. The [named selector still exists on main](https://github.com/wendylabsinc/WendyOS/blob/2071504a17e1be0ac86c95bb8f9846c9da4cb6c5/swift/WendyE2ETests/Tests/WendyE2ETests/HTTPAppFixtureGuardTests.swift#L29); the issue pages carry the public reproductions.

Draft device head `6fa289884d053fe51c38609084c471e39ab4b53e` contains qualified Swift replacements for the two LAN harness controls: actual positive selector execution, seven zero guarded contacts and one unguarded contact. The historical main reproductions remain correct; these draft fixes do not claim a merged resolution.

## Auth Modes — filed by the lane

| Issue | Tracker state |
|---|---|
| [WDY-4392 — CLI refuses to enroll a closed device with its verified owner key](https://linear.app/wendylabsinc/issue/WDY-4392/cli-refuses-to-enroll-a-closed-device-with-its-verified-owner-key) | Backlog |
| [WDY-4393 — Owner CLI can keep treating a reopened device as Closed after polling during restart](https://linear.app/wendylabsinc/issue/WDY-4393/owner-cli-can-keep-treating-a-reopened-device-as-closed-after-polling) | Done |
| [WDY-4446 — wendy install rejects the documented Linux Desktop and Headless Mac targets](https://linear.app/wendylabsinc/issue/WDY-4446/wendy-install-rejects-the-documented-linux-desktop-and-headless-mac) | Done |
| [WDY-4450 — Repeated LAN discovery drops the Closed marker for a trusted device](https://linear.app/wendylabsinc/issue/WDY-4450/repeated-lan-discovery-drops-the-closed-marker-for-a-trusted-device) | In Review |

## Apps & Deployments — filed by the lane

| Issue | Tracker state |
|---|---|
| [WDY-4373 — Dev registry cuts off active app layer uploads after 30 seconds](https://linear.app/wendylabsinc/issue/WDY-4373/dev-registry-cuts-off-active-app-layer-uploads-after-30-seconds) | Done |
| [WDY-4376 — Online WendyOS devices reject the Cloud deployment checkpoint and never start the app](https://linear.app/wendylabsinc/issue/WDY-4376/online-wendyos-devices-reject-the-cloud-deployment-checkpoint-and) | In Progress |
| [WDY-4377 — Enrolled WendyOS devices with no recorded OS type cannot register their deployment key](https://linear.app/wendylabsinc/issue/WDY-4377/enrolled-wendyos-devices-with-no-recorded-os-type-cannot-register) | Backlog |
| [WDY-4383 — Dev registry cannot list an app’s published artifacts](https://linear.app/wendylabsinc/issue/WDY-4383/dev-registry-cannot-list-an-apps-published-artifacts) | Done |
| [WDY-4384 — CLI requires --move to redeploy to a device after its old deployment was removed](https://linear.app/wendylabsinc/issue/WDY-4384/cli-requires-move-to-redeploy-to-a-device-after-its-old-deployment-was) | Backlog |
| [WDY-4385 — CLI refuses to create an app with an initial App operator grant](https://linear.app/wendylabsinc/issue/WDY-4385/cli-refuses-to-create-an-app-with-an-initial-app-operator-grant) | Backlog |

## Handed-in defects — attribution kept separate

| Issue | Tracker state |
|---|---|
| [WDY-4459 — `wendy app deploy --wait` exits 0 when a target device reports failed](https://linear.app/wendylabsinc/issue/WDY-4459/wendy-app-deploy-wait-exits-0-when-a-target-device-reports-failed) | Backlog |
| [WDY-4460 — `wendy device update --binary` leaves the device on the bundled agent when the OS build check fails](https://linear.app/wendylabsinc/issue/WDY-4460/wendy-device-update-binary-leaves-the-device-on-the-bundled-agent-when) | Done |
| [WDY-4461 — `wendy os update --pr N` checks the manifest version instead of the `pr-N` build the Builder stamps](https://linear.app/wendylabsinc/issue/WDY-4461/wendy-os-update-pr-n-checks-the-manifest-version-instead-of-the-pr-n) | Done |

The failed-start deploy defect was handed to Apps; its strict exit-status assertion belongs only to the Apps draft. The two handed-in OTA defects retain regression assertions in the known-issue PR; their obsolete markers were removed after the fix merged. Execution still needs the reboot fixture. They are not additional E2E-filed bugs.

The campaign's Local Chat cancellation finished its public assertions but failed coverage finalization because a child invocation had no counters. It remains a failed, zero-credit observation; no newly filed defect ID is claimed here. The two workspace-answer failures also remain observations rather than invented tickets. Earlier product issues referenced by specs are not attributed to these lanes merely because a regression test mentions them.
