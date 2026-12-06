#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    /// A single run name and its public dispatch journal. A launch error may occur
    /// after the child has started, so an unknown outcome consumes the intent.
    actor DevCloudSignedJourney {
        private static let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        private static let endpoint = "api.dev.wendy.sh:443"
        static let port = 50151

        struct Call: Codable {
            let arguments: [String]
            let direct: Bool
            let dispatchedAtNs: Int64
            var pid: String?
            var exit: Int?
            var reapedAtNs: Int64?
        }

        struct Journal: Codable {
            let name, privateState, privateProjection: String
            var privateStateRemoved = false
            var calls: [Call] = []
            var assetID: String?
            var principal: String?
            var recoveryAssetID: String?
            var enrollmentDispatched = false
            var retirementDispatched = false
            var retired = false
            var restartedOpen = false

            var mayRemoveState: Bool { !enrollmentDispatched || restartedOpen }

            mutating func reserve(_ arguments: [String], direct: Bool) throws -> Int {
                if arguments.starts(with: ["device", "enroll"]) {
                    guard !enrollmentDispatched else {
                        throw AppTerminalError("Enrollment already dispatched")
                    }
                    enrollmentDispatched = true
                }
                if arguments.starts(with: ["device", "unenroll"]) && arguments.contains("--yes") {
                    guard !retirementDispatched else {
                        throw AppTerminalError("Retirement already dispatched")
                    }
                    retirementDispatched = true
                }
                let index = calls.count
                calls.append(
                    Call(
                        arguments: arguments,
                        direct: direct,
                        dispatchedAtNs: Int64(Date().timeIntervalSince1970 * 1_000_000_000)
                    )
                )
                return index
            }
        }

        struct Leaf: Codable, Equatable { let principal, fingerprint, serial: String }

        /// A missing local CLI is known before dispatch; failures after this check
        /// still consume the one-shot intent because the child may have started.
        static func reserveIfExecutable(
            _ binary: URL,
            journal: inout Journal,
            arguments: [String],
            direct: Bool
        ) throws -> Int {
            let files = FileManager.default
            guard
                let attributes = try? files.attributesOfItem(atPath: binary.path),
                attributes[.type] as? FileAttributeType == .typeRegular,
                files.isExecutableFile(atPath: binary.path)
            else {
                throw AppTerminalError("CLI executable is unavailable before dispatch")
            }
            return try journal.reserve(arguments, direct: direct)
        }

        static func requirePrivateStateRemoval(
            at state: URL,
            expectedIdentity: DevCloudPrivateStore.Identity,
            allowed: Bool
        ) throws {
            guard allowed, try DevCloudPrivateStore.Identity(state) == expectedIdentity else {
                throw AppTerminalError("Private Agent state removal was not verified")
            }
        }

        let cli: WendyE2ESession
        let binary, state, artifacts, source, config: URL
        let environment: [String: String]
        private var journal: Journal
        private var diagnostics: [DevCloudCLIDiagnostics.Record] = []
        private var asset: DevEnrollmentAsset?
        private var leaf: Leaf?

        init(
            cli: WendyE2ESession,
            binary: URL,
            state: URL,
            artifacts: URL,
            source: URL,
            config: URL,
            environment: [String: String]
        ) throws {
            self.cli = cli
            self.binary = binary
            self.state = state
            self.artifacts = artifacts
            self.source = source
            self.config = config
            self.environment = environment
            guard
                !FileManager.default.fileExists(
                    atPath: artifacts.appendingPathComponent("dev-cloud-enrollment.json").path
                ),
                !FileManager.default.fileExists(
                    atPath: artifacts.appendingPathComponent("dev-cloud-cli-diagnostics.json").path
                )
            else {
                throw AppTerminalError("Existing Dev journal requires reconciliation")
            }
            journal = Journal(
                name: "e2e-dev-linux-" + UUID().uuidString.lowercased(),
                privateState: state.path,
                privateProjection: config.path
            )
            try JSONEncoder().encode(journal).write(
                to: artifacts.appendingPathComponent("dev-cloud-signed-journal.json"),
                options: .withoutOverwriting
            )
        }

        private func save() throws {
            try JSONEncoder().encode(journal).write(
                to: artifacts.appendingPathComponent("dev-cloud-signed-journal.json"),
                options: .atomic
            )
        }

        func reserveCall(_ arguments: [String], direct: Bool) throws -> Int {
            let index = try Self.reserveIfExecutable(
                binary,
                journal: &journal,
                arguments: arguments,
                direct: direct
            )
            try save()
            return index
        }

        func recordCallResult(
            _ index: Int,
            arguments: [String],
            processID: String?,
            exitCode: Int?,
            terminationSignal: Int32?,
            failed: Bool,
            timedOut: Bool,
            stdout: String,
            stderr: String,
            diagnosticSecrets: () throws -> [String]
        ) throws {
            journal.calls[index].pid = processID
            journal.calls[index].exit = exitCode
            journal.calls[index].reapedAtNs = Int64(
                Date().timeIntervalSince1970 * 1_000_000_000
            )
            try save()
            if arguments.starts(with: ["device", "enroll"]) {
                let pattern =
                    "cloud://" + NSRegularExpression.escapedPattern(for: Self.endpoint)
                    + "/tenant/" + Self.tenant + "/asset/([0-9a-f-]{36})"
                let matches = try NSRegularExpression(pattern: pattern)
                    .matches(
                        in: stderr,
                        range: NSRange(stderr.startIndex..., in: stderr)
                    )
                let ids = Set(
                    matches.compactMap { match in
                        Range(match.range(at: 1), in: stderr).map { String(stderr[$0]) }
                    }.filter(DevEnrollmentAsset.validID)
                )
                if ids.count == 1 { journal.recoveryAssetID = ids.first }
            }
            try save()
            if failed || timedOut || terminationSignal != nil {
                let diagnostic = DevCloudCLIDiagnostics.record(
                    command: arguments,
                    exit: exitCode ?? terminationSignal.map { -Int($0) } ?? -1,
                    stdout: stdout,
                    stderr: stderr,
                    secrets: try diagnosticSecrets()
                )
                diagnostics.append(diagnostic)
                try DevCloudCLIDiagnostics.write(
                    diagnostics,
                    to: artifacts.appendingPathComponent("dev-cloud-cli-diagnostics.json")
                )
            }
        }

        private func publicReceipt(_ name: String, _ fields: [String: Any]) throws {
            try JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]).write(
                to: artifacts.appendingPathComponent(name + ".json"),
                options: .withoutOverwriting
            )
        }

        /// Validate the copied CLI profile and private Agent state without a second process.
        /// Failures are collapsed here so private values cannot reach public artifacts.
        @discardableResult
        func privateObservation(_ phase: String) async throws -> String {
            do {
                guard
                    let leaf = try DevCloudPrivateObservation.observe(
                        phase,
                        config: config,
                        source: source,
                        state: state
                    )
                else { return "" }
                return String(decoding: try JSONEncoder().encode(leaf), as: UTF8.self)
            } catch {
                throw AppTerminalError("Private Dev observation failed: " + phase)
            }
        }

        private func call(_ arguments: [String], direct: Bool = true) async throws -> String {
            try await privateObservation("profile")
            let index = try reserveCall(arguments, direct: direct)
            let target = direct ? ["--device", "127.0.0.1:\(Self.port)"] : []
            let result = try await cli.run(
                executable: binary.path,
                arguments: ["--json"] + target + arguments,
                environment: environment,
                timeoutSeconds: 120,
                requireUTF8: true,
                recording: .privateCommand
            )
            try recordCallResult(
                index,
                arguments: arguments,
                processID: result.processID,
                exitCode: result.status.exitCode,
                terminationSignal: result.status.terminationSignal,
                failed: result.status.isFailure,
                timedOut: result.timedOut,
                stdout: result.stdout,
                stderr: result.stderr,
                diagnosticSecrets: {
                    try DevCloudPrivateObservation.diagnosticSecrets(config: config)
                }
            )
            guard result.status.isSuccess && !result.timedOut,
                result.descendantCleanupRequired != true,
                !result.stdout.contains("PRIVATE KEY"), !result.stderr.contains("PRIVATE KEY"),
                direct || result.stderr.isEmpty
            else { throw AppTerminalError("Dev CLI failed at recorded call \(index + 1)") }
            return result.stdout
        }

        private func roster() async throws -> [[String: Any]] {
            let text = try await call(
                ["cloud", "discover", "--all", "--cloud-grpc", Self.endpoint],
                direct: false
            )
            let envelope = Data(("{\"rows\":" + text + "}").utf8)
            let row = try WendyFixtureJSON.object(envelope, requireUniqueKeys: true)
            guard let rows = row["rows"] as? [[String: Any]] else {
                throw DevEnrollmentAsset.Mismatch()
            }
            return rows
        }

        private func installedLeaf() async throws -> Leaf {
            let text = try await privateObservation("leaf")
            return try JSONDecoder().decode(Leaf.self, from: Data(text.utf8))
        }

        func requireOpen() async throws {
            try DevCloudEnrollmentFixture.DeviceObservation.accessOpen.check(
                try await call(["device", "access"])
            )
        }

        func enrollAndRetire() async throws {
            let existing = try DevEnrollmentAsset.beforeEnrollment(
                try await roster(),
                name: journal.name
            )
            let response = try await call([
                "device", "enroll", "--name", journal.name, "--cloud-grpc", Self.endpoint,
            ])
            let issued = try DevEnrollmentAsset(
                issued: response,
                name: journal.name,
                tenant: Self.tenant,
                endpoint: Self.endpoint,
                existingAssetIDs: existing
            )
            asset = issued
            journal.assetID = issued.assetID
            journal.principal = issued.principal
            try save()
            let installed = try await installedLeaf()
            guard installed.principal == issued.principal else {
                throw DevEnrollmentAsset.Mismatch()
            }
            leaf = installed
            try await privateObservation("state")
            try publicReceipt("dev-cloud-roster-row", issued.selected(in: try await roster()))
            try DevCloudEnrollmentFixture.DeviceObservation.accessEnrolled.check(
                try await call(["device", "access"])
            )
            try DevCloudEnrollmentFixture.DeviceObservation.readOnlyInfo.check(
                try await call(["device", "info", "--read-only"])
            )
            let preflight = try await call([
                "device", "unenroll", "--check", "--asset-id", issued.assetID, "--cloud-grpc",
                Self.endpoint,
            ])
            let facts = try issued.verifiedRetirementResponse(
                WendyFixtureJSON.object(Data(preflight.utf8), requireUniqueKeys: true),
                endpoint: Self.endpoint,
                preflight: true,
                fingerprint: nil,
                serial: nil
            )
            try publicReceipt("dev-cloud-preflight", facts)
            guard try await installedLeaf() == installed else {
                throw DevEnrollmentAsset.Mismatch()
            }
            _ = try issued.selected(in: await roster())
            try await retireIfBound()
        }

        func retireIfBound() async throws {
            guard let issued = asset, let expected = leaf, !journal.retirementDispatched else {
                return
            }
            guard try await installedLeaf() == expected, expected.principal == issued.principal
            else {
                throw DevEnrollmentAsset.Mismatch()
            }
            let response = try await call([
                "device", "unenroll", "--asset-id", issued.assetID, "--cloud-grpc", Self.endpoint,
                "--yes",
            ])
            let facts = try issued.verifiedRetirementResponse(
                WendyFixtureJSON.object(Data(response.utf8), requireUniqueKeys: true),
                endpoint: Self.endpoint,
                preflight: false,
                fingerprint: expected.fingerprint,
                serial: expected.serial
            )
            try publicReceipt("dev-cloud-unenrollment", facts)
            try issued.requireRetired(from: await roster())
            journal.retired = true
            try save()
        }

        func verifyRestart() async throws {
            guard journal.retired else { throw DevEnrollmentAsset.Mismatch() }
            try await requireOpen()
            try await privateObservation("reset")
            try publicReceipt(
                "dev-cloud-after-reset",
                ["shape": "open", "enrollmentKeysRemoved": true, "cloudAssetAbsent": true]
            )
            journal.restartedOpen = true
            try save()
        }

        func recordStateRemoval() throws {
            guard mayRemoveState, !FileManager.default.fileExists(atPath: state.path) else {
                throw AppTerminalError("Private Agent state removal was not verified")
            }
            journal.privateStateRemoved = true
            try save()
        }

        var mayRemoveState: Bool { journal.mayRemoveState }
    }
#endif

#if (os(Linux) || os(macOS)) && arch(arm64)
    extension DevCloudSignedJourney {
        static func run(cli: WendyE2ESession, agentBin: URL, artifacts: URL) async throws {
            let env = ProcessInfo.processInfo.environment
            try #require(
                DevCloudEnrollmentFixture.enabled && WendyE2EEnvironment.isolation == .perTest
            )
            try #require(
                try String(contentsOfFile: "/proc/sys/kernel/hostname", encoding: .utf8)
                    == "lima-e2e-coverage-runtime\n"
            )
            for key in [
                "WENDY_DEVICE", "WENDY_AGENT_SOCKET", "WENDY_CLOUD_INSECURE", "WENDY_TLS_DEBUG",
                "WENDY_E2E_CLOUD_READ_ONLY", "WENDY_E2E_HTTP_APP", "WENDY_E2E_LAN_READ_ONLY",
            ] {
                try #require((env[key] ?? "").isEmpty)
            }
            for kind in ["mnt", "pid"] {
                let current = try FileManager.default.destinationOfSymbolicLink(
                    atPath: "/proc/self/ns/" + kind
                )
                let outer = try #require(env["WENDY_E2E_OUTER_" + kind.uppercased()])
                try #require(
                    AgentLifecycleFixture.privateNamespace(kind, current: current, outer: outer)
                )
            }
            let home = try #require(cli.env["HOME"])
            let configDir = try #require(cli.env["WENDY_CONFIG_DIR"])
            let source = URL(fileURLWithPath: try #require(WendyE2EEnvironment.cliAuthConfigPath))
            let run = URL(fileURLWithPath: try #require(WendyE2EEnvironment.runDirectory))
            let counters = URL(fileURLWithPath: try #require(cli.env["GOCOVERDIR"]))
            let current = try String(
                contentsOf: run.appendingPathComponent("coverage/current-test.txt"),
                encoding: .utf8
            )
            try #require(artifacts.path == current && counters.path == current + "/coverage/go")
            let cliBin = URL(fileURLWithPath: try #require(WendyE2EEnvironment.cliBinDirectory))
            struct Capture: Decodable {
                struct Binary: Decodable { let sha256: String }
                let binaries: [String: Binary]
            }
            let capture = try JSONDecoder().decode(
                Capture.self,
                from: Data(contentsOf: run.appendingPathComponent("coverage/source.json"))
            )
            for (dir, name) in [(cliBin, "wendy"), (agentBin, "wendy-agent")] {
                let hash = try AppsFixtureFiles.withDirectory(cli, path: dir.path) {
                    try $0.sha256(name, limit: 1 << 30).hex
                }
                try #require(hash == capture.binaries[name]?.sha256)
            }
            let files = FileManager.default
            let state = URL(fileURLWithPath: home).appendingPathComponent(
                "dev-cloud-agent-" + UUID().uuidString.lowercased()
            )
            let environment = [
                "HOME": home, "WENDY_CONFIG_DIR": configDir, "WENDY_SECRET_STORE": "file",
                "PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "CI": "1", "WENDY_ANALYTICS": "false",
                "WENDY_RUN_NO_CLOUD_FALLBACK": "1", "WENDY_NO_UPDATE_CHECK": "1",
                "GOCOVERDIR": counters.path,
            ]
            let journey = try DevCloudSignedJourney(
                cli: cli,
                binary: cliBin.appendingPathComponent("wendy"),
                state: state,
                artifacts: artifacts,
                source: source,
                config: URL(fileURLWithPath: configDir).appendingPathComponent("config.json"),
                environment: environment
            )
            try await journey.privateObservation("initial")
            let receipt = artifacts.appendingPathComponent("dev-cloud-containerd.json")
            let store = try DevCloudPrivateStore(cli: cli, receipt: receipt)
            try files.createDirectory(
                at: state,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let owned = try DevCloudPrivateStore.Identity(state)
            do {
                try Data("local\n".utf8).write(
                    to: state.appendingPathComponent("network-access"),
                    options: .withoutOverwriting
                )
                try await store.start()
                let socket = try await store.socket
                let original = try DevCloudPrivateStore.Identity(socket, socket: true)
                struct Daemon: Decodable { let pid: Int32 }
                let daemon = try JSONDecoder().decode(Daemon.self, from: Data(contentsOf: receipt))
                    .pid
                _ = try await store.emptyInventory()
                let first = try await DevEnrollmentAgent.withAgent(
                    1,
                    cli: cli,
                    bins: agentBin,
                    state: state,
                    socket: socket,
                    daemon: daemon,
                    port: port,
                    timeoutSeconds: 600,
                    scenarioCounters: counters,
                    ready: { try await journey.requireOpen() }
                ) { process in
                    do { try await journey.enrollAndRetire() } catch {
                        do { try await journey.retireIfBound() } catch let cleanup {
                            throw DevCloudEnrollmentProjection.CleanupFailure(
                                primary: error,
                                cleanup: cleanup
                            )
                        }
                        throw error
                    }
                    let exit = try await process.wait(deadline: .now.advanced(by: .seconds(15)))
                    try exit.requireCleanForegroundExit()
                }
                try await journey.privateObservation("reset")
                try #require(try DevCloudPrivateStore.Identity(socket, socket: true) == original)
                _ = try await store.emptyInventory()
                let second = try await DevEnrollmentAgent.withAgent(
                    2,
                    cli: cli,
                    bins: agentBin,
                    state: state,
                    socket: socket,
                    daemon: daemon,
                    port: port,
                    scenarioCounters: counters,
                    ready: { try await journey.verifyRestart() }
                ) { process in
                    _ = try await DevCloudPrivateStore.stopDaemon(process)
                }
                try #require(
                    first != second
                        && (try DevCloudPrivateStore.Identity(socket, socket: true)) == original
                )
                try await journey.privateObservation("state")
                try await journey.privateObservation("profile")
                let identities = [first, second].map { ["pid": $0] }
                try JSONEncoder().encode(identities).write(
                    to: artifacts.appendingPathComponent("dev-cloud-signed-agents.json"),
                    options: .withoutOverwriting
                )
            } catch {
                do { try await store.stop() } catch let cleanup {
                    throw DevCloudEnrollmentProjection.CleanupFailure(
                        primary: error,
                        cleanup: cleanup
                    )
                }
                throw error
            }
            try await store.stop()
            try DevCloudSignedJourney.requirePrivateStateRemoval(
                at: state,
                expectedIdentity: owned,
                allowed: await journey.mayRemoveState
            )
            try await store.remove()
            try files.removeItem(at: state)
            try await journey.recordStateRemoval()
        }
    }
#elseif os(Linux)
    extension DevCloudSignedJourney {
        static func run(cli: WendyE2ESession, agentBin: URL, artifacts: URL) async throws {
            throw AppTerminalError("Signed Dev enrollment requires the dedicated arm64 guest")
        }
    }
#endif
