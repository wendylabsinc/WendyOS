import Foundation
import Testing

@testable import SwiftE2ETestingCLI

@Suite
struct Go2ReplayRecoveryTests {
    @Test
    func `accepts only a complete passing case receipt set after successful coordination`() {
        let states = [state("normal"), state("historical-cdr"), state("pixel-format")]

        #expect(
            Go2ReplayRecovery.decide(
                states: states,
                coordinatorSucceeded: true,
                expectedCaseNames: ["normal", "historical-cdr", "pixel-format"]
            ) == .complete
        )
    }

    @Test
    func `rejects missing or failed case receipts after successful coordination`() {
        #expect(
            Go2ReplayRecovery.decide(
                states: [state("normal")],
                coordinatorSucceeded: true,
                expectedCaseNames: ["normal", "historical-cdr"]
            ) == .retain("successful exit lacks passing receipts for every replay case")
        )

        #expect(
            Go2ReplayRecovery.decide(
                states: [state("normal"), state("historical-cdr", passed: false)],
                coordinatorSucceeded: true,
                expectedCaseNames: ["normal", "historical-cdr"]
            ) == .retain("successful exit lacks passing receipts for every replay case")
        )
    }

    @Test
    func `cleans only one valid owned label after namespace drain`() {
        let active = state(
            "pixel-format",
            ownedLabel: "ci-go2-abcdef012345",
            namespaceDrained: true,
            passed: false
        )

        #expect(
            Go2ReplayRecovery.decide(
                states: [state("normal"), active],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .clean("ci-go2-abcdef012345")
        )
    }

    @Test
    func `retains ownership when namespace drain is uncertain or label is invalid`() {
        #expect(
            Go2ReplayRecovery.decide(
                states: [
                    state("normal", ownedLabel: "ci-go2-abcdef012345", namespaceDrained: false)
                ],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .retain("namespace drain uncertain; retained owned node ci-go2-abcdef012345")
        )

        #expect(
            Go2ReplayRecovery.decide(
                states: [state("normal", ownedLabel: "external-node", namespaceDrained: true)],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .retain("invalid ownership label; retained resources")
        )
    }

    @Test
    func `refuses conflicting ownership and uncertain unlabeled state`() {
        #expect(
            Go2ReplayRecovery.decide(
                states: [
                    state("normal", ownedLabel: "ci-go2-abcdef012345", namespaceDrained: true),
                    state(
                        "pixel-format",
                        ownedLabel: "ci-go2-012345abcdef",
                        namespaceDrained: true
                    ),
                ],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .retain("multiple camera labels are recorded; retained resources")
        )

        #expect(
            Go2ReplayRecovery.decide(
                states: [state("normal", namespaceDrained: false)],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .retain("case state says a namespace may still be active; retained resources")
        )
    }

    @Test
    func `allows failed coordination without a case to recover resources`() {
        #expect(
            Go2ReplayRecovery.decide(
                states: [],
                coordinatorSucceeded: false,
                expectedCaseNames: nil
            ) == .complete
        )
    }

    @Test
    func `verifies successful evidence and removes only regular test binaries`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let state = state("normal")
        try fixture.write(state)
        try fixture.writeBuildEvidence()
        try fixture.writeEvidence()
        let binary = fixture.output.appendingPathComponent("capture.test")
        try Data([1, 2, 3]).write(to: binary)

        let result = try await Go2ReplayRecovery.execute(
            prepared: fixture.prepared,
            output: fixture.output,
            coordinatorSucceeded: true,
            cli: URL(fileURLWithPath: "/bin/true")
        )

        #expect(result.replayPassed)
        #expect(!FileManager.default.fileExists(atPath: binary.path))
        let evidence = try fixture.readEvidence()
        #expect(evidence["physical_acceptance"] as? String == "not_run")
        #expect(evidence["replay_passed"] as? Bool == true)
    }

    @Test
    func `runs exact-label recovery only after a drained state and records a failed attempt`()
        async throws
    {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write(
            state(
                "normal",
                ownedLabel: "ci-go2-abcdef012345",
                namespaceDrained: true,
                passed: false
            )
        )
        try fixture.writeEvidence()
        let recorder = CleanupRecorder()

        let result = try await Go2ReplayRecovery.execute(
            prepared: fixture.prepared,
            output: fixture.output,
            coordinatorSucceeded: false,
            cli: URL(fileURLWithPath: "/bin/true"),
            runCleanup: { label, _ in
                await recorder.record(label)
                return 0
            }
        )

        #expect(await recorder.labels == ["ci-go2-abcdef012345"])
        #expect(!result.replayPassed)
        #expect(result.cleanup.contains("exact-label node removed"))
        let evidence = try fixture.readEvidence()
        #expect(evidence["replay_passed"] as? Bool == false)
        #expect(evidence["cleanup"] as? String == result.cleanup)
    }

    @Test
    func `retains uncertain resources and binaries without calling cleanup`() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try fixture.write(
            state(
                "normal",
                ownedLabel: "ci-go2-abcdef012345",
                namespaceDrained: false,
                passed: false
            )
        )
        try fixture.writeEvidence()
        let binary = fixture.output.appendingPathComponent("capture.test")
        try Data([1]).write(to: binary)
        let recorder = CleanupRecorder()

        await #expect(throws: (any Error).self) {
            try await Go2ReplayRecovery.execute(
                prepared: fixture.prepared,
                output: fixture.output,
                coordinatorSucceeded: false,
                cli: URL(fileURLWithPath: "/bin/true"),
                runCleanup: { label, _ in
                    await recorder.record(label)
                    return 0
                }
            )
        }

        #expect(await recorder.labels.isEmpty)
        #expect(FileManager.default.fileExists(atPath: binary.path))
        let evidence = try fixture.readEvidence()
        #expect(evidence["replay_passed"] as? Bool == false)
        #expect((evidence["cleanup"] as? String)?.contains("drain uncertain") == true)
    }

    private func state(
        _ name: String,
        ownedLabel: String? = nil,
        namespaceDrained: Bool = true,
        passed: Bool = true
    ) -> Go2ReplayCaseWorkflow.State {
        Go2ReplayCaseWorkflow.State(
            caseName: name,
            ownedLabel: ownedLabel,
            namespaceDrained: namespaceDrained,
            cleanup: "fixture",
            passed: passed,
            log: nil
        )
    }

    private actor CleanupRecorder {
        private(set) var labels: [String] = []

        func record(_ label: String) {
            labels.append(label)
        }
    }

    private struct Fixture {
        let root: URL
        let prepared: URL
        let output: URL

        init() throws {
            root = FileManager.default.temporaryDirectory
                .appendingPathComponent("go2-recovery-tests-\(UUID().uuidString)")
            prepared = root.appendingPathComponent("prepared", isDirectory: true)
            output = prepared.appendingPathComponent(
                "run-\(String(repeating: "a", count: 32))",
                isDirectory: true
            )
            for directory in [root, prepared, output] {
                try FileManager.default.createDirectory(
                    at: directory,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
            }
        }

        func remove() {
            try? FileManager.default.removeItem(at: root)
        }

        func write(_ state: Go2ReplayCaseWorkflow.State) throws {
            try Go2ReplayCaseWorkflow.encode(state).write(
                to: output.appendingPathComponent("case-state-\(state.caseName).json")
            )
        }

        func writeBuildEvidence() throws {
            let build = Go2ReplayBuildEvidence(
                replaySourceCommit: String(repeating: "a", count: 40),
                binarySHA256: [:],
                sourceHashes: [:],
                mutations: []
            )
            try JSONEncoder().encode(build).write(
                to: output.appendingPathComponent("build-inputs.log")
            )
        }

        func writeEvidence() throws {
            let evidence: [String: Any] = [
                "physical_acceptance": "not_run",
                "recording_sha256": String(repeating: "a", count: 64),
                "plan_sha256": String(repeating: "b", count: 64),
                "replay_manifest_sha256": String(repeating: "c", count: 64),
                "source_hashes": [String: String](),
                "replay_passed": false,
                "cases": [String: String](),
                "cleanup": "not_run",
            ]
            try JSONSerialization.data(withJSONObject: evidence)
                .write(to: output.appendingPathComponent("evidence.json"))
        }

        func readEvidence() throws -> [String: Any] {
            try #require(
                JSONSerialization.jsonObject(
                    with: Data(contentsOf: output.appendingPathComponent("evidence.json"))
                ) as? [String: Any]
            )
        }
    }
}
