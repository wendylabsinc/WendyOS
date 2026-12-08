#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    @Suite struct DevCloudSignedJourneyControls {
        @Test func unknownDispatchRemainsConsumedAfterReadingJournal() throws {
            let enrollment = ["device", "enroll", "--name", "owned"]
            let preflight = ["device", "unenroll", "--check", "--asset-id", "owned"]
            let retirement = ["device", "unenroll", "--asset-id", "owned", "--yes"]
            for command in [enrollment, retirement] {
                var journal = DevCloudSignedJourney.Journal(
                    name: "owned",
                    privateState: "/stage/state",
                    privateProjection: "/stage/cli/config.json"
                )
                let index = try journal.reserve(preflight, direct: true)
                try #require(!journal.retirementDispatched && index == 0)
                let dispatched = try journal.reserve(command, direct: true)
                let saved = try JSONEncoder().encode(journal)
                var retained = try JSONDecoder().decode(
                    DevCloudSignedJourney.Journal.self,
                    from: saved
                )
                #expect(
                    retained.calls[dispatched].pid == nil && retained.calls[dispatched].exit == nil
                )
                #expect(throws: AppTerminalError.self) {
                    _ = try retained.reserve(command, direct: true)
                }
                #expect(retained.calls.count == 2 && !retained.retired)
            }
        }

        @Test func enrollmentDispatchCannotBeRepeatedAfterAnUnknownResult() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            let index = try journal.reserve(
                ["device", "enroll", "--name", "owned"],
                direct: true
            )
            let encoded = try JSONEncoder().encode(journal)
            var recovered = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: encoded
            )

            #expect(recovered.enrollmentDispatched)
            #expect(recovered.calls[index].pid == nil)
            #expect(recovered.calls[index].exit == nil)
            #expect(throws: AppTerminalError.self) {
                _ = try recovered.reserve(
                    ["device", "enroll", "--name", "owned"],
                    direct: true
                )
            }
            #expect(recovered.calls.count == 1)
        }

        @Test func retirementCheckDoesNotConsumeTheSingleRetirementDispatch() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            let preflight = try journal.reserve(
                ["device", "unenroll", "--check", "--asset-id", "owned"],
                direct: true
            )
            #expect(!journal.retirementDispatched)
            let retirement = try journal.reserve(
                ["device", "unenroll", "--asset-id", "owned", "--yes"],
                direct: true
            )

            #expect(journal.retirementDispatched)
            #expect(preflight == 0 && retirement == 1)
            #expect(journal.calls[preflight].arguments.contains("--check"))
            #expect(journal.calls[retirement].arguments.contains("--yes"))
            #expect(throws: AppTerminalError.self) {
                _ = try journal.reserve(
                    ["device", "unenroll", "--asset-id", "owned", "--yes"],
                    direct: true
                )
            }
            #expect(journal.calls.count == 2)
        }

        @Test func missingLocalCliLeavesRetirementDispatchAvailable() throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            let binary = root.appendingPathComponent("wendy")
            let arguments = ["device", "unenroll", "--asset-id", "owned", "--yes"]
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: root.appendingPathComponent("state").path,
                privateProjection: root.appendingPathComponent("config.json").path
            )

            #expect(throws: AppTerminalError.self) {
                _ = try DevCloudSignedJourney.reserveIfExecutable(
                    binary,
                    journal: &journal,
                    arguments: arguments,
                    direct: true
                )
            }
            #expect(!journal.retirementDispatched && journal.calls.isEmpty)

            try Data("synthetic executable".utf8).write(to: binary)
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: binary.path)
            #expect(throws: AppTerminalError.self) {
                _ = try DevCloudSignedJourney.reserveIfExecutable(
                    binary,
                    journal: &journal,
                    arguments: arguments,
                    direct: true
                )
            }
            #expect(!journal.retirementDispatched && journal.calls.isEmpty)

            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: binary.path)
            let index = try DevCloudSignedJourney.reserveIfExecutable(
                binary,
                journal: &journal,
                arguments: arguments,
                direct: true
            )
            #expect(index == 0)
            #expect(journal.retirementDispatched && journal.calls.count == 1)
            #expect(journal.calls[index].arguments == arguments)
        }

        @Test func stateRemovalWaitsForVerifiedOpenRestartAfterEnrollment() throws {
            var journal = DevCloudSignedJourney.Journal(
                name: "owned",
                privateState: "/stage/state",
                privateProjection: "/stage/cli/config.json"
            )
            #expect(journal.mayRemoveState)

            _ = try journal.reserve(["device", "enroll", "--name", "owned"], direct: true)
            #expect(!journal.mayRemoveState)

            journal.retired = true
            #expect(!journal.mayRemoveState)

            journal.restartedOpen = true
            #expect(journal.mayRemoveState)
        }

        @Test func replacedPrivateAgentStateIsPreservedWhileProjectionIsCleaned() async throws {
            let files = FileManager.default
            let home = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            let configDirectory = home.appendingPathComponent(".wendy")
            let source = home.appendingPathComponent("owner.json")
            let projection = configDirectory.appendingPathComponent("config.json")
            let state = home.appendingPathComponent("agent-state")
            let original = home.appendingPathComponent("original-agent-state")
            try files.createDirectory(at: home, withIntermediateDirectories: false)
            try files.createDirectory(at: configDirectory, withIntermediateDirectories: false)
            try files.createDirectory(at: state, withIntermediateDirectories: false)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: configDirectory.path)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: state.path)
            defer { try? files.removeItem(at: home) }
            try Data("owner config".utf8).write(to: source)
            try Data("private copy".utf8).write(to: projection)
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: projection.path)
            try Data("original private state".utf8).write(to: state.appendingPathComponent("state"))
            let identity = try DevCloudPrivateStore.Identity(state)

            var failure: (any Error)?
            do {
                try await DevCloudEnrollmentProjection.withCleanup(
                    home: home.path,
                    work: home.path + "/work",
                    configDirectory: configDirectory.path,
                    source: source.path
                ) {
                    try files.moveItem(at: state, to: original)
                    try files.createDirectory(
                        at: state,
                        withIntermediateDirectories: false,
                        attributes: [.posixPermissions: 0o700]
                    )
                    try DevCloudSignedJourney.requirePrivateStateRemoval(
                        at: state,
                        expectedIdentity: identity,
                        allowed: true
                    )
                }
            } catch { failure = error }

            #expect(failure is AppTerminalError)
            #expect(try Data(contentsOf: source) == Data("owner config".utf8))
            #expect(
                try Data(contentsOf: original.appendingPathComponent("state"))
                    == Data("original private state".utf8)
            )
            #expect(files.fileExists(atPath: state.path))
            #expect(!files.fileExists(atPath: projection.path))
        }

        @Test func limitedEnrollmentRunnerRequiresAnExplicitConfigFixture() async throws {
            let runner = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
                .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
                .appendingPathComponent("Scripts/E2ETest.sh")
            let source = try String(contentsOf: runner, encoding: .utf8)
            let options = try #require(source.range(of: "LIMITED_AUTH=false"))
            let optionsEnd = try #require(source[options.lowerBound...].range(of: "\nCLI_USER="))
            let resolver = try #require(source.range(of: "resolve_cli_auth_config_path() {"))
            let resolverEnd = try #require(source[resolver.lowerBound...].range(of: "\n}\n"))
            let code = [
                String(source[options.lowerBound..<optionsEnd.lowerBound]),
                String(source[resolver.lowerBound..<resolverEnd.upperBound]),
                "CLI_AUTH_CONFIG_PATH=\nCLI_ADDRESS=\nresolve_cli_auth_config_path",
            ].joined(separator: "\n")
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent(UUID().uuidString)
            try FileManager.default.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? FileManager.default.removeItem(at: root) }
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let result = try await session.run(
                executable: "/bin/bash",
                arguments: ["-c", code],
                environment: [
                    "PATH": "/usr/bin:/bin",
                    "HOME": root.path,
                    "WENDY_E2E_DEV_ENROLLMENT": "true",
                ],
                timeoutSeconds: 5
            )
            #expect(!result.status.isSuccess)
            #expect(result.stdout.isEmpty)
            #expect(
                result.stderr.contains("explicit limited --cli-auth-config fixture")
            )
        }

        @Test func diagnosticWriteFailureCannotRepeatRetirement() async throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: root.path
            )
            let arguments = ["device", "unenroll", "--asset-id", "owned", "--yes"]
            let binary = root.appendingPathComponent("wendy")
            try Data("#!/bin/sh\nexit 0\n".utf8).write(to: binary, options: .withoutOverwriting)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: binary.path)
            let journalURL = root.appendingPathComponent("dev-cloud-signed-journal.json")
            let journey = try DevCloudSignedJourney(
                cli: session,
                binary: binary,
                state: root.appendingPathComponent("state"),
                artifacts: root,
                source: root.appendingPathComponent("owner.json"),
                config: root.appendingPathComponent("config.json"),
                environment: ["PATH": "/usr/bin:/bin"]
            )
            let index = try await journey.reserveCall(arguments, direct: true)
            let retirementLog = root.appendingPathComponent("retirement.log")
            let result = try await session.run(
                executable: "/bin/sh",
                arguments: [
                    "-c", "printf retire >> \"$1\"; printf '{}\\n'; exit 7", "sh",
                    retirementLog.path,
                ],
                environment: ["PATH": "/usr/bin:/bin"],
                timeoutSeconds: 5,
                requireUTF8: true,
                recording: .privateCommand
            )
            #expect(result.status.exitCode == 7)
            #expect(result.status.terminationSignal == nil)
            #expect(!result.timedOut)
            #expect(result.status.isFailure)

            let diagnosticsURL = root.appendingPathComponent("dev-cloud-cli-diagnostics.json")
            try files.createDirectory(at: diagnosticsURL, withIntermediateDirectories: false)
            await #expect(throws: POSIXError.self) {
                try await journey.recordCallResult(
                    index,
                    arguments: arguments,
                    processID: result.processID,
                    exitCode: result.status.exitCode,
                    terminationSignal: result.status.terminationSignal,
                    failed: result.status.isFailure,
                    timedOut: result.timedOut,
                    stdout: result.stdout,
                    stderr: "synthetic failure\n",
                    diagnosticSecrets: { [] }
                )
            }

            let recovered = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: Data(contentsOf: journalURL)
            )
            #expect(recovered.calls.count == 1)
            #expect(recovered.calls[index].arguments == arguments)
            #expect(recovered.calls[index].pid == result.processID)
            #expect(try #require(Int(recovered.calls[index].pid ?? "")) > 1)
            #expect(recovered.calls[index].exit == 7)
            #expect(recovered.calls[index].dispatchedAtNs > 0)
            #expect(
                try #require(recovered.calls[index].reapedAtNs)
                    >= recovered.calls[index].dispatchedAtNs
            )
            #expect(recovered.retirementDispatched && !recovered.retired)
            await #expect(throws: AppTerminalError.self) {
                _ = try await journey.reserveCall(arguments, direct: true)
            }
            #expect(recovered.calls.count == 1)
            #expect(try String(contentsOf: retirementLog, encoding: .utf8) == "retire")
            #expect(
                (try files.contentsOfDirectory(atPath: root.path)).filter {
                    $0.hasPrefix(".dev-cloud-cli-diagnostics.json.")
                }.isEmpty
            )
        }

        @Test func localObservationFailureLeavesOneCleanupDispatchAvailable() async throws {
            let fixture = try DevCloudPrivateObservationControls.Fixture()
            defer { fixture.cleanup() }
            let files = FileManager.default
            let artifacts = fixture.root.appendingPathComponent("artifacts")
            try files.createDirectory(at: artifacts, withIntermediateDirectories: false)
            let binary = URL(fileURLWithPath: "/usr/bin/false")
            let session = try await WendyE2ESession.begin(
                for: .current,
                workingDirectory: fixture.root.path
            )
            let journey = try DevCloudSignedJourney(
                cli: session,
                binary: binary,
                state: fixture.state,
                artifacts: artifacts,
                source: fixture.source,
                config: fixture.config,
                environment: ["PATH": "/usr/bin:/bin"]
            )
            let arguments = ["device", "unenroll", "--asset-id", "owned", "--yes"]
            let parkedConfig = fixture.root.appendingPathComponent("config.parked")
            try files.moveItem(at: fixture.config, to: parkedConfig)

            await #expect(throws: AppTerminalError.self) {
                _ = try await journey.call(arguments)
            }
            var journal = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: Data(
                    contentsOf: artifacts.appendingPathComponent("dev-cloud-signed-journal.json")
                )
            )
            #expect(journal.calls.isEmpty)
            #expect(!journal.retirementDispatched)

            try files.moveItem(at: parkedConfig, to: fixture.config)
            await #expect(throws: AppTerminalError.self) {
                _ = try await journey.call(arguments)
            }
            journal = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: Data(
                    contentsOf: artifacts.appendingPathComponent("dev-cloud-signed-journal.json")
                )
            )
            #expect(journal.calls.count == 1)
            #expect(journal.retirementDispatched)
            #expect(journal.calls[0].pid != nil)
            #expect(journal.calls[0].exit == 1)
            #expect(journal.calls[0].reapedAtNs != nil)
            let firstDispatchPID = try #require(journal.calls[0].pid)

            await #expect(throws: AppTerminalError.self) {
                _ = try await journey.call(arguments)
            }
            journal = try JSONDecoder().decode(
                DevCloudSignedJourney.Journal.self,
                from: Data(
                    contentsOf: artifacts.appendingPathComponent("dev-cloud-signed-journal.json")
                )
            )
            #expect(journal.calls.count == 1)
            #expect(journal.calls[0].pid == firstDispatchPID)
        }
    }
#endif
