import Foundation
import Testing
import WendyE2ETesting

/// Inert recovery files only. No valid live cleanup continuation is invoked.
@Suite(.enabled(if: authModesLocalTestsSupported, "Requires a local POSIX CLI"))
struct AuthModesCleanupPreflightTests {
    private let endpoint = "cleanup-metadata.invalid:443"
    private let tenant = "cleanup-metadata"
    private struct Stored: Equatable {
        let data: Data?
        let mode: Int
    }

    private func fixture(
        _ root: URL,
        cloud: String? = "cleanup-metadata.invalid:443",
        tenant: String? = "cleanup-metadata"
    ) -> AuthModesLiveFixture {
        AuthModesLiveFixture(
            device: "inert-device.local",
            resource: "inert-resource",
            holder: "inert",
            recoveryDirectory: root.path,
            cloudGRPC: cloud,
            tenant: tenant,
            mdnsInstance: nil,
            disposableEnrollment: false
        )
    }

    private func write(_ data: Data, to path: URL) throws {
        try data.write(to: path)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: path.path)
    }

    private func retained(_ root: URL) throws -> [String: Stored] {
        var result = [String: Stored]()
        for path in [""] + (try FileManager.default.subpathsOfDirectory(atPath: root.path)) {
            let url = path.isEmpty ? root : root.appendingPathComponent(path)
            let attributes = try FileManager.default.attributesOfItem(atPath: url.path)
            result[path] = Stored(
                data: attributes[.type] as? FileAttributeType == .typeRegular
                    ? try Data(contentsOf: url) : nil,
                mode: (attributes[.posixPermissions] as! NSNumber).intValue
            )
        }
        return result
    }

    private func withFiles(
        _ recorder: WendyE2ERecorder,
        _ body: (WendyE2ESession, URL, String) async throws -> Void
    ) async throws {
        let root = try AuthModesInstallerFixture.privateRoot()
        let marker = "inert-cleanup-payload-" + UUID().uuidString
        var failure: (any Error)?
        do {
            // Single cleanup owner, including a failed session setup or body.
            defer { AuthModesInstallerFixture.remove(root) }
            let cli = try await WendyE2ESession.begin(
                for: WendyE2EMachine.cli,
                workingDirectory: root.path,
                env: [
                    "HOME": root.path,
                    "WENDY_CONFIG_DIR": root.appendingPathComponent("unused").path,
                    "PATH": "",
                ],
                recorder: recorder
            )
            do { try await body(cli, root, marker) } catch { failure = error }
            do { try await cli.end() } catch { failure = failure ?? error }
            for path in try FileManager.default.subpathsOfDirectory(
                atPath: recorder.testDirectoryPath
            ) {
                if let data = try? Data(
                    contentsOf: URL(fileURLWithPath: recorder.testDirectoryPath)
                        .appendingPathComponent(path)
                ) {
                    let omitted = data.range(of: Data(marker.utf8)) == nil
                    try #require(omitted, "Inert payload must not enter artifacts")
                }
            }
        } catch { failure = failure ?? error }
        try #require(!FileManager.default.fileExists(atPath: root.path))
        let privateError = failure.map { !String(reflecting: $0).contains(marker) } ?? true
        try #require(privateError)
        print("Cleanup controls: private payload omitted; owned root removed")
        if let failure { throw failure }
    }

    @Test(.timeLimit(.minutes(1)))
    func `saved owner metadata and binding checks preserve the original journal`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await withFiles(recorder) { cli, root, marker in
            let owner = root.appendingPathComponent("owner")
            try FileManager.default.createDirectory(
                at: owner,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let saved = owner.appendingPathComponent("config.json")
            let path = root.appendingPathComponent("journal.json")
            let journal: [String: Any] = [
                "device": "inert-device.local", "resource": "inert-resource",
                "cloudMayExist": true, "opaque": marker,
            ]
            let good = try JSONSerialization.data(withJSONObject: [
                "opaque": marker,
                "auth": [
                    [
                        "cloudGRPC": endpoint,
                        "certificates": [
                            [
                                "principalUri": "spiffe://wendy.sh/tenant/" + tenant
                                    + "/operator/inert"
                            ]
                        ],
                    ]
                ],
            ])
            func bytes(_ object: [String: Any]) throws -> Data {
                try JSONSerialization.data(withJSONObject: object)
            }
            var wrongDevice = journal
            wrongDevice["device"] = "other.local"
            var wrongResource = journal
            wrongResource["resource"] = "other"
            var noCloud = journal
            noCloud.removeValue(forKey: "cloudMayExist")
            var falseCloud = journal
            falseCloud["cloudMayExist"] = false
            var stringCloud = journal
            stringCloud["cloudMayExist"] = "false"
            // Cases with valid preflight bytes stop at cleanupJournal. Refusals
            // use the actual cleanup entry; no valid continuation is invoked.
            let cases: [(String, [String: Any], Data?, String?, String?, Bool)] = [
                ("wrong device", wrongDevice, good, endpoint, tenant, false),
                ("wrong resource", wrongResource, good, endpoint, tenant, false),
                ("omitted Cloud marker", noCloud, nil, nil, nil, true),
                ("false Cloud marker", falseCloud, nil, nil, nil, true),
                ("Cloud marker and no endpoint", journal, good, nil, tenant, false),
                ("missing saved owner copy", journal, nil, endpoint, tenant, false),
                (
                    "structurally empty saved copy", journal, Data("{}".utf8), endpoint, tenant,
                    false
                ),
                ("different endpoint", journal, good, "other.invalid:443", tenant, false),
                ("different tenant", journal, good, endpoint, "other", false),
                ("missing tenant and ordinary copy", journal, good, endpoint, nil, false),
                (
                    "truthy string marker and missing copy", stringCloud, nil, endpoint, tenant,
                    false
                ),
                ("matching saved copy", journal, good, endpoint, tenant, true),
            ]
            for (name, object, data, cloud, tenantID, accepted) in cases {
                try write(bytes(object), to: path)
                if let data {
                    try write(data, to: saved)
                } else if FileManager.default.fileExists(atPath: saved.path) {
                    try FileManager.default.removeItem(at: saved)
                }
                let target = fixture(root, cloud: cloud, tenant: tenantID)
                let before = try retained(root)
                if accepted {
                    let actual = try target.cleanupJournal(cli)
                    let exact = actual == (try Data(contentsOf: path))
                    try #require(exact)
                } else {
                    await #expect(
                        throws: AuthModesLiveFixture.CleanupPreflightFailure.invalidSavedState
                    ) {
                        try await target.cleanup(cli)
                    }
                }
                let unchanged = try retained(root) == before
                try #require(unchanged)
                print("Cleanup metadata: \(name) — accepted=\(accepted)")
            }
            for value in [NSNull(), 0, "", [Any](), [String: Any]()] as [Any] {
                var local = noCloud
                local["cloudMayExist"] = value
                try write(bytes(local), to: path)
                let data = try fixture(root, cloud: nil, tenant: nil).cleanupJournal(cli)
                let exact = data == (try Data(contentsOf: path))
                try #require(exact)
            }
            // Alter only an opaque value in otherwise valid inputs. Foundation
            // accepts their lossy repairs, so strict UTF-8 is the deciding check.
            func invalidUTF8(_ data: Data) -> Data {
                var data = data
                data[data.range(of: Data(marker.utf8))!.lowerBound] = 0xff
                return data
            }
            for (j, c) in [
                (invalidUTF8(try bytes(journal)), good), (try bytes(journal), invalidUTF8(good)),
            ] {
                let repairedJournal =
                    try AuthModesJSON.object(String(decoding: j, as: UTF8.self)) as? [String: Any]
                let repairedBinding = repairedJournal?["device"] as? String == "inert-device.local"
                try #require(repairedBinding)
                try AuthModesInstalledConfig.validate(
                    Data(String(decoding: c, as: UTF8.self).utf8),
                    endpoint: endpoint,
                    tenant: tenant
                )
                try write(j, to: path)
                try write(c, to: saved)
                let before = try retained(root)
                await #expect(
                    throws: AuthModesLiveFixture.CleanupPreflightFailure.invalidSavedState
                ) {
                    try await fixture(root).cleanup(cli)
                }
                let unchanged = try retained(root) == before
                try #require(unchanged)
            }
            try #require(!FileManager.default.fileExists(atPath: recorder.recordPath))
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func `missing paths are no ops while retained unreadable journals refuse`() async throws {
        let recorder = try WendyE2ERecorder(filePath: #filePath, function: #function, line: #line)
        try await withFiles(recorder) { cli, root, _ in
            let absent = root.appendingPathComponent("absent")
            print("Cleanup lookup stage: absent root")
            try await fixture(absent).cleanup(cli)
            try #require(!FileManager.default.fileExists(atPath: absent.path))
            print("Cleanup lookup stage: absent journal")
            try await fixture(root).cleanup(cli)
            let file = root.appendingPathComponent("regular-file")
            try write(Data(), to: file)
            print("Cleanup lookup stage: non-directory root")
            try await fixture(file).cleanup(cli)
            try #require(try Data(contentsOf: file).isEmpty)
            let path = root.appendingPathComponent("journal.json")
            let original = Data(
                "{\"device\":\"inert-device.local\",\"resource\":\"inert-resource\"}".utf8
            )
            try write(original, to: path)
            for (target, restoreMode) in [(path, 0o600), (root, 0o700)] {
                print("Cleanup lookup stage: permission refusal, restore mode=\(restoreMode)")
                try FileManager.default.setAttributes(
                    [.posixPermissions: 0],
                    ofItemAtPath: target.path
                )
                defer {
                    try? FileManager.default.setAttributes(
                        [.posixPermissions: restoreMode],
                        ofItemAtPath: target.path
                    )
                }
                await #expect(
                    throws: AuthModesLiveFixture.CleanupPreflightFailure.invalidSavedState
                ) {
                    try await fixture(root).cleanup(cli)
                }
                let mode =
                    try FileManager.default.attributesOfItem(atPath: target.path)[.posixPermissions]
                    as? NSNumber
                try #require(mode?.intValue == 0)
                try FileManager.default.setAttributes(
                    [.posixPermissions: restoreMode],
                    ofItemAtPath: target.path
                )
                let unchanged = try Data(contentsOf: path) == original
                try #require(unchanged)
            }
            try #require(!FileManager.default.fileExists(atPath: recorder.recordPath))
            print(
                "Cleanup lookup: ENOENT/ENOTDIR no-op; unreadable file and EACCES refuse without mutation"
            )
        }
    }

    @Test(.timeLimit(.minutes(1)))
    func `checked journal pipe is private and leaves no copy on consumer interruption`()
        async throws
    {
        #if os(macOS) || os(Linux)
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            try await withFiles(recorder) { cli, root, marker in
                let original = try JSONSerialization.data(withJSONObject: [
                    "device": "inert-device.local",
                    "resource": "inert-resource", "opaque": marker,
                ])
                let path = root.appendingPathComponent("journal.json")
                try write(original, to: path)
                let before = try retained(root)
                let pipeCLI = try await WendyE2ESession.begin(
                    for: cli.machine,
                    workingDirectory: root.path,
                    env: [
                        "PATH": "/usr/bin:/bin", "HOME": root.path,
                        "WENDY_CONFIG_DIR": root.appendingPathComponent("unused").path,
                    ],
                    recorder: recorder
                )
                let candidate = try fixture(root).cleanupJournal(cli)
                let checked = try #require(candidate)
                let normal = try await AuthModesLiveFixture.handoffCleanupInput(
                    checked,
                    cli: pipeCLI,
                    executable: "/bin/cat",
                    timeoutSeconds: 10
                )
                let exactNormal = normal.stdout == original
                let normalSuccess = normal.exit.isSuccess
                let normalErrorEmpty = normal.stderr.isEmpty
                try #require(normalSuccess)
                try #require(normalErrorEmpty)
                try #require(exactNormal)
                // Independent interruption observation uses an actually live
                // consumer after it has received the original checked bytes.
                try await pipeCLI.withProcess(
                    executable: "/bin/cat",
                    mode: .pipes,
                    timeoutSeconds: 10,
                    recording: .privateCommand
                ) { process in
                    let deadline = ContinuousClock.now.advanced(by: .seconds(10))
                    try await process.write(Array(checked), deadline: deadline)
                    var received = Data()
                    while received.count < checked.count,
                        let bytes = try await process.readStdout(deadline: deadline)
                    {
                        received.append(contentsOf: bytes)
                    }
                    try Data("changed original after preflight".utf8).write(to: path)
                    let exact = received == original
                    try #require(exact)
                    try await process.signal(15, deadline: deadline)
                    let exit = try await process.wait(deadline: deadline)
                    try #require(!exit.timedOut && exit.signal == 15)
                    let emptyError = try await process.stderrSnapshot().isEmpty
                    try #require(emptyError)
                }
                try write(original, to: path)
                let unchanged = try retained(root) == before
                try #require(unchanged, "Pipe handoff must leave no extra recovery file")
                print(
                    "Verification-only inert consumers: normal EOF and SIGTERM; exact private bytes; no product cleanup"
                )
            }
        #else
            throw AuthModesLiveFixture.CleanupPreflightFailure.localCLIRequired
        #endif
    }
}
