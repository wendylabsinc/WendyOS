#if os(macOS) || os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting

    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    struct DevCloudPrivateStoreControls {
        private enum InspectionFailure: Error, Sendable {
            case inventoryWasNotEmpty
        }

        private actor StopCounter {
            private var value = 0

            func increment() { value += 1 }
            func count() -> Int { value }
        }

        private actor ProcessCapture {
            private var value: Int32?

            func record(_ pid: Int32) { value = pid }
            func pid() -> Int32? { value }
        }

        private enum SimulatedFailure: Error {
            case scenarioAssertionFailed
        }

        @Test func failedScenarioAssertionReapsTheOwnedProcessAndKeepsTheSessionUsable() async throws {
            let session = try await WendyE2ESession.begin(for: .current)
            let capture = ProcessCapture()

            do {
                try await session.withProcess(
                    executable: "/bin/sleep",
                    arguments: ["30"],
                    timeoutSeconds: 5
                ) { process in
                    await capture.record(await process.pid)
                    throw SimulatedFailure.scenarioAssertionFailed
                }
                Issue.record("The simulated CLI assertion failure was hidden")
            } catch is SimulatedFailure {
                // Preserve the primary assertion failure after child cleanup.
            }

            let pid = try #require(await capture.pid())
            #expect(kill(pid, 0) == -1 && errno == ESRCH)
            let followUp = try await session.run(executable: "/usr/bin/true", timeoutSeconds: 5)
            #expect(followUp.status.isSuccess)
            try await session.end()
        }

        @Test func inventoryRefusalStillStopsTheOwnedRuntime() async throws {
            let stopCounter = StopCounter()
            let session = try await WendyE2ESession.begin(for: .current)
            let exit = try await session.withProcess(
                executable: "/bin/sleep",
                arguments: ["30"],
                timeoutSeconds: 5
            ) { process in
                let pid = await process.pid
                let outcome = try await DevCloudPrivateStore.inspectThenStop(
                    inspect: { throw InspectionFailure.inventoryWasNotEmpty },
                    stop: {
                        await stopCounter.increment()
                        try await process.cleanup()
                        return 0
                    }
                )
                #expect(outcome.inventory == nil)
                #expect(outcome.inspectionError is InspectionFailure)
                #expect(outcome.exit == 0)
                try await process.cleanup()
                #expect(kill(pid, 0) == -1 && errno == ESRCH)
                return outcome.exit
            }

            #expect(exit == 0)
            #expect(await stopCounter.count() == 1)
            try await session.end()
        }

        @Test func runtimeEnvironmentContainsOnlyItsPathAndPrivateHome() {
            let environment = DevCloudPrivateStore.processEnvironment(
                path: "/fixture/bin",
                home: "/fixture/private/home"
            )

            #expect(
                environment == [
                    "PATH": "/fixture/bin",
                    "HOME": "/fixture/private/home",
                ]
            )
            #expect(environment["WENDY_CONFIG_DIR"] == nil)
            #expect(environment["GOCOVERDIR"] == nil)
        }

        @Test func privateRuntimeSocketPathStaysBelowTheUnixLimit() throws {
            let root = try DevCloudPrivateStore.makePrivateRuntimeRoot()
            defer { try? FileManager.default.removeItem(at: root) }
            let socket = root.appendingPathComponent("c.sock")
            #expect(socket.path.utf8.count < 100)
            #expect(!socket.path.contains("synthetic"))
        }

        @Test(arguments: ["containerd", "ctr"])
        func resolvesOnlyExecutableFilesInPathOrder(name: String) throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
                .resolvingSymlinksInPath()
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            let early = root.appendingPathComponent("first")
            let late = root.appendingPathComponent("second")
            for dir in [early, late] {
                try files.createDirectory(at: dir, withIntermediateDirectories: false)
            }
            let first = early.appendingPathComponent(name)
            let second = late.appendingPathComponent(name)
            let path = early.path + ":" + late.path
            func resolved() -> String? { DevCloudPrivateStore.tool(name, on: path) }

            #expect(resolved() == nil)
            try files.createDirectory(at: first, withIntermediateDirectories: false)
            #expect(resolved() == nil)
            try Data().write(to: second)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: second.path)
            #expect(resolved() == second.path)
            try files.removeItem(at: first)
            try Data().write(to: first)
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: first.path)
            #expect(resolved() == second.path)
            try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: first.path)
            #expect(resolved() == first.path)
            try files.removeItem(at: first)
            try files.createSymbolicLink(at: first, withDestinationURL: second)
            #expect(DevCloudPrivateStore.tool(name, on: early.path) == second.path)
            try files.removeItem(at: second)
            #expect(resolved() == nil)
            try files.createDirectory(at: second, withIntermediateDirectories: false)
            #expect(resolved() == nil)
        }

        @Test(arguments: [[], ["ctr"], ["containerd"]] as [[String]])
        func recordsAllMissingToolsBeforeCreatingTheStore(available: [String]) async throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            defer { try? files.removeItem(at: root) }
            let names = ["containerd", "ctr"]
            for name in names {
                let entry = root.appendingPathComponent(name)
                if available.contains(name) {
                    try Data("#!/bin/sh\n: > \"$0-ran\"\nexit 1\n".utf8).write(to: entry)
                    try files.setAttributes([.posixPermissions: 0o700], ofItemAtPath: entry.path)
                } else {
                    try files.createDirectory(at: entry, withIntermediateDirectories: false)
                }
            }
            let receipt = root.appendingPathComponent("receipt.json")
            let cli = try await WendyE2ESession.begin(for: .current, workingDirectory: root.path)
            let store = try DevCloudPrivateStore(cli: cli, receipt: receipt, searchPath: root.path)
            await #expect(throws: AppTerminalError.self) { try await store.start() }
            let data = try Data(contentsOf: receipt)
            let facts = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
            #expect(facts["missingTools"] as? [String] == names.filter { !available.contains($0) })
            #expect(facts["privateState"] == nil && facts["directoryIdentity"] == nil)
            #expect(facts["pid"] == nil && facts["startTicks"] == nil)
            #expect(facts["socketIdentity"] == nil)
            #expect(Set(try files.contentsOfDirectory(atPath: root.path)) == Set(names + ["receipt.json"]))
            try await store.stop()
            try await store.remove()
            #expect(try Data(contentsOf: receipt) == data)
            try await cli.end()
        }

        @Test func unixConnectionRequiresBothOwnedEndpoints() {
            let listener =
                #"u_str ESTAB 0 0 /tmp/owned/c.sock 101 * 201 users:(("containerd",pid=10,fd=7))"#
            let client = #"u_str ESTAB 0 0 * 201 * 101 users:(("wendy-agent",pid=20,fd=9))"#
            func match(_ output: String) -> Bool {
                DevEnrollmentAgent.connected(output, socket: "/tmp/owned/c.sock", daemon: 10, agent: 20)
            }
            let pair = listener + "\n" + client
            #expect(match(pair))
            #expect(!match(listener))
            #expect(!match(pair.replacingOccurrences(of: "pid=20,", with: "pid=200,")))
            #expect(!match(pair.replacingOccurrences(of: "* 201 * 101", with: "* 201 * 103")))
            #expect(!match(pair.replacingOccurrences(of: "/tmp/owned", with: "/tmp/peer")))
        }

        @Test func readsAgentAccessAndReadOnlyPlatformFromTheirOwnFields() throws {
            typealias Observation = DevCloudEnrollmentFixture.DeviceObservation
            try Observation.accessOpen.check(#"{"shape":"open"}"#)
            try Observation.accessEnrolled.check(#"{"shape":"enrolled"}"#)
            try Observation.readOnlyInfo.check(#"{"os":"ubuntu","cpuArchitecture":"arm64"}"#)
            #expect(throws: AppTerminalError.self) {
                try Observation.accessOpen.check(#"{"shape":"enrolled","note":"open"}"#)
            }
            #expect(throws: AppTerminalError.self) {
                try Observation.accessEnrolled.check(#"{"shape":"open","note":"enrolled"}"#)
            }
            for output in [
                #"{"os":"ubuntu","architecture":"arm64"}"#,
                #"{"os":"linux","cpuArchitecture":"arm64"}"#,
                #"{"os":"ubuntu","cpuArchitecture":"amd64"}"#,
            ] {
                #expect(throws: AppTerminalError.self) { try Observation.readOnlyInfo.check(output) }
            }
            #expect(throws: WendyFixtureJSON.Failure.self) {
                try Observation.accessOpen.check(#"{"shape":"enrolled","shape":"open"}"#)
            }
        }

        @Test func storeCustodyRejectsRedirectedOrPermissivePaths() throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try files.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? files.removeItem(at: root) }
            let owned = root.appendingPathComponent("owned")
            try files.createDirectory(
                at: owned,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let expected = try DevCloudPrivateStore.Identity(owned)
            let encoded = try JSONSerialization.jsonObject(with: JSONEncoder().encode(expected))
            let fields = try #require(encoded as? [String: NSNumber])
            #expect(Set(fields.keys) == ["dev", "ino", "uid"])
            #expect(fields["dev"]?.uint64Value == expected.device)
            #expect(fields["ino"]?.uint64Value == expected.inode)
            #expect(fields["uid"]?.uint32Value == expected.uid)
            let alias = root.appendingPathComponent("alias")
            try files.createSymbolicLink(at: alias, withDestinationURL: owned)
            #expect(throws: AppTerminalError.self) { try DevCloudPrivateStore.Identity(alias) }
            try files.setAttributes([.posixPermissions: 0o755], ofItemAtPath: owned.path)
            #expect(throws: AppTerminalError.self) { try DevCloudPrivateStore.Identity(owned) }
            try files.moveItem(at: owned, to: root.appendingPathComponent("prior"))
            try files.createDirectory(
                at: owned,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            #expect(try DevCloudPrivateStore.Identity(owned) != expected)
        }

        @Test func replacedPrivateRuntimeIsNotRemoved() throws {
            let files = FileManager.default
            let root = files.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            let runtime = root.appendingPathComponent("runtime")
            let original = root.appendingPathComponent("runtime-original")
            try files.createDirectory(at: root, withIntermediateDirectories: false)
            try files.createDirectory(
                at: runtime,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? files.removeItem(at: root) }
            let originalMarker = runtime.appendingPathComponent("owned")
            try Data("original runtime".utf8).write(to: originalMarker)
            let expected = try DevCloudPrivateStore.Identity(runtime)

            try files.moveItem(at: runtime, to: original)
            let retainedMarker = original.appendingPathComponent("owned")
            try files.createDirectory(
                at: runtime,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let replacementMarker = runtime.appendingPathComponent("replacement")
            try Data("replacement runtime".utf8).write(to: replacementMarker)

            #expect(throws: AppTerminalError.self) {
                try DevCloudPrivateStore.removeOwnedStore(
                    at: runtime,
                    expectedIdentity: expected,
                    mountInfo: ""
                )
            }
            #expect(try Data(contentsOf: retainedMarker) == Data("original runtime".utf8))
            #expect(try Data(contentsOf: replacementMarker) == Data("replacement runtime".utf8))
        }

        #if os(Linux)
            @Test(
                .enabled(
                    if: ProcessInfo.processInfo.environment["WENDY_E2E_DEV_STORE_CONTROLS"]
                        == "true"
                )
            )
            func bothDisposableAgentsUseTheSameEmptyStore() async throws {
                let env = ProcessInfo.processInfo.environment
                try #require(env["WENDY_E2E_DEV_ENROLLMENT"] != "true")
                try #require(
                    try String(contentsOfFile: "/proc/sys/kernel/hostname", encoding: .utf8)
                        == "wendy-dev-store\n"
                )
                try #require(
                    try FileManager.default.contentsOfDirectory(atPath: "/sys/class/net") == ["lo"]
                )
                for kind in ["pid", "mnt", "net", "uts"] {
                    let actual = try FileManager.default.destinationOfSymbolicLink(
                        atPath: "/proc/self/ns/" + kind
                    )
                    let outer = try #require(env["WENDY_E2E_OUTER_" + kind.uppercased()])
                    try #require(
                        AgentLifecycleFixture.privateNamespace(kind, current: actual, outer: outer)
                    )
                }
                let artifacts = URL(
                    fileURLWithPath: try #require(env["WENDY_E2E_DEV_STORE_ARTIFACTS"])
                )
                let bins = URL(fileURLWithPath: try #require(env["WENDY_E2E_DEV_STORE_BIN_DIR"]))
                try await CLIAndAgentScenario().run(
                    authenticated: false,
                    isolation: .perTest
                ) { cli, _ in
                    let receipt = artifacts.appendingPathComponent("dev-cloud-containerd.json")
                    let store = try DevCloudPrivateStore(cli: cli, receipt: receipt)
                    do {
                        try await store.start()
                        let socket = try await store.socket
                        let original = try DevCloudPrivateStore.Identity(socket, socket: true)
                        struct Daemon: Decodable { let pid: Int32 }
                        let daemon = try JSONDecoder().decode(
                            Daemon.self,
                            from: Data(contentsOf: receipt)
                        ).pid
                        let state = artifacts.appendingPathComponent("agent")
                        try FileManager.default.createDirectory(
                            at: state,
                            withIntermediateDirectories: false,
                            attributes: [.posixPermissions: 0o700]
                        )
                        try Data("local\n".utf8).write(
                            to: state.appendingPathComponent("network-access"),
                            options: .withoutOverwriting
                        )
                        // A successful ctr call must still fail admission when the owned store has a lease.
                        let witness = "store-control-" + UUID().uuidString.lowercased()
                        let cleanEnv = ["PATH": try #require(env["PATH"]), "HOME": artifacts.path]
                        func ctr(_ args: [String]) async throws {
                            let result = try await cli.run(
                                executable: "/usr/bin/env",
                                arguments: ["ctr", "--address", socket.path] + args,
                                environment: cleanEnv,
                                timeoutSeconds: 5,
                                recording: .privateCommand
                            )
                            try result.requireSuccess()
                        }
                        try await ctr(["namespaces", "create", witness])
                        try await ctr(["--namespace", witness, "leases", "create", "--id", witness])
                        await #expect(throws: AppTerminalError.self) {
                            try await store.emptyInventory()
                        }
                        try await ctr(["--namespace", witness, "leases", "delete", witness])
                        try await ctr(["namespaces", "remove", witness])
                        _ = try await store.emptyInventory()
                        let first = try await observeAgent(
                            1,
                            cli: cli,
                            bins: bins,
                            state: state,
                            socket: socket,
                            daemon: daemon
                        )
                        try #require(
                            try DevCloudPrivateStore.Identity(socket, socket: true) == original
                        )
                        _ = try await store.emptyInventory()
                        let second = try await observeAgent(
                            2,
                            cli: cli,
                            bins: bins,
                            state: state,
                            socket: socket,
                            daemon: daemon
                        )
                        try #require(first != second)
                        try #require(
                            try DevCloudPrivateStore.Identity(socket, socket: true) == original
                        )
                    } catch {
                        do { try await store.stop() } catch let cleanup { Issue.record(cleanup) }
                        // Keep the failed store and its receipt for the owner.
                        throw error
                    }
                    try await store.stop()
                    try await store.remove()
                    struct Removed: Decodable {
                        let privateState: String
                        let privateStateRemoved: Bool
                        let binarySHA256: [String: String]
                        let nativeCapture: Bool
                        let forcedCleanup: Bool
                        let inspectionFailed: Bool
                        let exit: Int32
                    }
                    let finished = try JSONDecoder().decode(
                        Removed.self,
                        from: Data(contentsOf: receipt)
                    )
                    try #require(
                        Set(finished.binarySHA256.keys) == ["containerd", "ctr"]
                            && finished.exit == 0 && !finished.forcedCleanup
                            && !finished.inspectionFailed && !finished.nativeCapture
                            && finished.privateStateRemoved
                            && !FileManager.default.fileExists(atPath: finished.privateState)
                    )
                }
            }

            private func observeAgent(
                _ ordinal: Int,
                cli: WendyE2ESession,
                bins: URL,
                state: URL,
                socket: URL,
                daemon: Int32
            ) async throws -> Int32 {
                try await DevEnrollmentAgent.withAgent(
                    ordinal, cli: cli, bins: bins, state: state, socket: socket, daemon: daemon, ready: {
                    let client = bins.appendingPathComponent("wendy")
                    let clientEnvironment = [
                        "HOME": state.appendingPathComponent("native-\(ordinal)").path, "PATH": "/usr/bin:/bin", "WENDY_ANALYTICS": "false",
                        "WENDY_RUN_NO_CLOUD_FALLBACK": "1", "WENDY_NO_UPDATE_CHECK": "1",
                    ]
                    for observation in [DevCloudEnrollmentFixture.DeviceObservation.accessOpen, .readOnlyInfo] {
                        try await observation.read(
                            cli: cli, binary: client, port: 50051, environment: clientEnvironment
                        )
                    }
                    let apps = try await cli.run(
                        executable: client.path,
                        arguments: [
                            "--device", "127.0.0.1:50051", "--json", "device", "apps", "list",
                        ],
                        environment: clientEnvironment,
                        timeoutSeconds: 10,
                        recording: .privateCommand
                    )
                    try apps.requireSuccess()
                    let rows = try #require(
                        try JSONSerialization.jsonObject(with: Data(apps.stdout.utf8)) as? [Any]
                    )
                    try #require(rows.isEmpty)
                    }
                ) { process in
                    _ = try await DevCloudPrivateStore.stopDaemon(process)
                }
            }
        #endif
    }
#endif
