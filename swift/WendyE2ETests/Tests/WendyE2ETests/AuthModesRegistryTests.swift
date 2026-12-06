import Foundation
import Testing
import WendyE2ETesting

private let authModesNativeRegistryEnabled: Bool = {
    #if os(Linux)
        ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY"] == "true"
            && WendyE2EMachine.cli.isLocal && WendyE2EMachine.agent.isLocal
    #else
        false
    #endif
}()

@Suite(
    .serialized,
    .enabled(
        if: authModesNativeRegistryEnabled,
        "Requires the explicitly provisioned private builder, target store and writable runtime directories"
    )
)
struct AuthModesRegistryTests {
    /** Real current CLI/Agent and a harmless application; backend image/task and
     HTTP observations independently establish what was deployed and running.
     Cleanup removes exact preflighted app IDs, then disposes private Closed state. */
    @Test(.timeLimit(.minutes(6)))
    func `A12 A13 A18 operator lifecycle and keyless delivery preserve exact owned images`()
        async throws
    {
        #if os(Linux)
            try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_DISPOSABLE_AGENT"]
                    == "true",
                "Opted-in registry requires an explicitly disposable guest"
            )
            let lifecycle =
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_APP_LIFECYCLE"] == "true"
            print("Auth registry tier: " + (lifecycle ? "lifecycle" : "deploy-only"))
            let path = try #require(
                ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_REGISTRY_FIXTURE"]
            )
            let descriptor = try AuthModesRegistryFixture.Descriptor.load(
                path,
                lifecycle: lifecycle
            )
            let artifacts = URL(
                fileURLWithPath: try WendyE2ERecorder(
                    filePath: #filePath,
                    function: #function,
                    line: #line
                ).testDirectoryPath
            )
            try await CLIAndAgentScenario().run(authenticated: false) { cli, _ in
                let agent = try AuthModesOwnedAgent(
                    cli: cli,
                    artifacts: artifacts,
                    containerdAddress: descriptor.containerdAddress,
                    registryAddress: "127.0.0.1:5000"
                )
                try await agent.withCleanup { agent in
                    let fixture = AuthModesRegistryFixture(
                        descriptor: descriptor,
                        cli: cli,
                        root: agent.root
                    )
                    let images = try await fixture.imageRefs()
                    let containers = try await fixture.containerIDs()
                    // Preflight BOTH IDs/refs outside the cleanup/mutation guard.
                    try #require(containers.isDisjoint(with: [fixture.app, fixture.keylessApp]))
                    try #require(!images.keys.contains(where: fixture.ownsImage))
                    var failure: (any Error)?
                    do {
                        let owner = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "registry-owner",
                            address: agent.address
                        )
                        let operatorKey = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "registry-operator",
                            address: agent.address
                        )
                        try await agent.start()
                        // Qualify only the live fixture's separable local journal
                        // entry points. No physical/Cloud cleanup is invoked.
                        let journalTarget = AuthModesLiveFixture(
                            device: agent.address,
                            resource: "test-owned-registry-agent",
                            holder: "explicitly disposable guest",
                            recoveryDirectory: agent.root.path,
                            cloudGRPC: nil,
                            tenant: nil,
                            mdnsInstance: nil,
                            disposableEnrollment: false
                        )
                        let initial: [String: Any] = [
                            "device": journalTarget.device, "resource": journalTarget.resource,
                            "apps": ["stale initial entry"], "name": "stale initial name",
                            "future": [
                                "values": [NSNull(), true, Int64(9_007_199_254_740_993)],
                                "note": "journal φ",
                            ],
                            "binding": [
                                "device": journalTarget.device, "resource": journalTarget.resource,
                            ],
                        ]
                        try JSONSerialization.data(withJSONObject: initial).write(
                            to: agent.root.appendingPathComponent("initial.json")
                        )
                        // Keep the live caller's baseline-read -> initialize ->
                        // close ordering; the journal precedes any deployment.
                        let baseline = try await owner.success(
                            ["device", "apps", "list"],
                            connectionNotice: true
                        )
                        try baseline.stdoutBytes.write(
                            to: agent.root.appendingPathComponent("baseline-apps.json")
                        )
                        try await journalTarget.initializeJournal(cli)
                        let journalPath = agent.root.appendingPathComponent("journal.json")
                        let initialMode =
                            try FileManager.default.attributesOfItem(atPath: journalPath.path)[
                                .posixPermissions
                            ] as? NSNumber
                        try #require(initialMode?.intValue == 0o600)
                        let initialized = try #require(
                            try AuthModesJSON.object(
                                String(contentsOf: journalPath, encoding: .utf8)
                            ) as? [String: Any]
                        )
                        let journalName = try #require(initialized["name"] as? String)
                        try #require(
                            journalName.range(
                                of: "^auth-modes-[0-9a-f]{12}$",
                                options: .regularExpression
                            ) != nil
                        )
                        var expectedInitial = initial
                        expectedInitial["apps"] = [String]()
                        expectedInitial["name"] = journalName
                        let initialFields = NSDictionary(dictionary: initialized).isEqual(
                            to: expectedInitial
                        )
                        try #require(initialFields)
                        func reserveAppInJournal(_ name: String) async throws {
                            let before = try Data(contentsOf: journalPath)
                            var expected = try #require(
                                try AuthModesJSON.object(String(decoding: before, as: UTF8.self))
                                    as? [String: Any]
                            )
                            var apps = try #require(expected["apps"] as? [String])
                            apps.append(name)
                            expected["apps"] = apps
                            let reader = try FileHandle(forReadingFrom: journalPath)
                            defer {
                                do { try reader.close() } catch {
                                    Issue.record(error, "Journal reader close failed")
                                }
                            }
                            try await journalTarget.recordApp(cli, name: name)
                            let oldBytes = try reader.readToEnd()
                            let replacedAtomically = oldBytes == before
                            try #require(replacedAtomically)
                            let actual = try #require(
                                try AuthModesJSON.object(
                                    String(contentsOf: journalPath, encoding: .utf8)
                                ) as? [String: Any]
                            )
                            let preservedFields = NSDictionary(dictionary: actual).isEqual(
                                to: expected
                            )
                            try #require(preservedFields)
                            let attributes = try FileManager.default.attributesOfItem(
                                atPath: journalPath.path
                            )
                            try #require(
                                (attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600
                            )
                            print(
                                "Local journal: actual app reserved atomically before deployment; all opaque fields/bindings retained"
                            )
                        }
                        _ = try await owner.success(["device", "access", "close", "--yes"])
                        try await agent.restartAfterMutation()
                        try await owner.access(shape: "closed", role: "owner")
                        try await agent.requireRegistryListener()
                        _ = try await owner.success([
                            "device", "keys", "add", operatorKey.publicExport.path,
                            "--role", "operator", "--label", operatorKey.name,
                        ])
                        try await operatorKey.access(shape: "closed", role: "operator")
                        try #require(try await fixture.inventory(owner).isEmpty)
                        let port = try AuthModesOwnedAgent.portPair()
                        let project = try await fixture.buildProject(port: port)
                        var previousDigest = ""
                        var controlMarker = ""
                        var controlVersion = ""
                        var deployments = [(owner, "1.0.0", "off"), (operatorKey, "2.0.0", "off")]
                        if lifecycle { deployments.append((operatorKey, "3.0.0", "force")) }
                        var streamViewer: AuthModesComputer?
                        for (computer, version, chunking) in deployments {
                            let marker = "Auth Modes " + version + "\n"
                            try fixture.prepare(
                                project,
                                app: fixture.app,
                                version: version,
                                marker: marker,
                                network: lifecycle
                            )
                            if !lifecycle {
                                let config =
                                    try AuthModesJSON.object(
                                        String(
                                            contentsOf: project.appendingPathComponent(
                                                "wendy.json"
                                            ),
                                            encoding: .utf8
                                        )
                                    ) as? [String: Any]
                                #expect(config?["entitlements"] == nil)
                            }
                            if version == "1.0.0" { try await reserveAppInJournal(fixture.app) }
                            let result = try await fixture.deploy(
                                computer,
                                project: project,
                                chunking: chunking,
                                mode: chunking == "off" ? ["--deploy"] : ["--user-args=--marker"]
                            )
                            try result.result.requireSuccess()
                            let delivered = (result.stdout + result.stderr).replacingOccurrences(
                                of: "\r\n",
                                with: "\n"
                            )
                            #expect(
                                delivered.contains(
                                    chunking == "off" ? "created (not started)" : marker
                                )
                            )
                            let inventory = try await fixture.inventory(computer)
                            try #require(inventory.count == 1)
                            #expect(
                                inventory[0].name == fixture.app && inventory[0].version == version
                                    && inventory[0].runningState == "STOPPED"
                            )
                            let digest = try await fixture.imageDigest(
                                app: fixture.app,
                                project: project,
                                version: version,
                                marker: marker
                            )
                            #expect(digest != previousDigest)
                            previousDigest = digest
                            controlMarker = marker
                            controlVersion = version
                            if !lifecycle {
                                #expect(
                                    try await fixture.backend(["tasks", "list", "--quiet"]).isEmpty
                                )
                            }
                            if chunking == "off" && lifecycle {
                                let viewer = try await AuthModesComputer.create(
                                    cli: cli,
                                    root: agent.root,
                                    name: "app-viewer-" + version,
                                    address: agent.address
                                )
                                _ = try await owner.success([
                                    "device", "keys", "add", viewer.publicExport.path,
                                    "--role", "viewer", "--label", viewer.name,
                                ])
                                try await viewer.access(shape: "closed", role: "viewer")
                                streamViewer = viewer
                                #expect(
                                    try await !fixture.backend(["tasks", "list", "--quiet"]).split(
                                        whereSeparator: \.isNewline
                                    ).contains(Substring(fixture.app))
                                )
                                _ = try await viewer.refused(
                                    ["device", "apps", "start", fixture.app, "--detach"],
                                    diagnostic: "needs the operator role"
                                )
                                #expect(
                                    try await !fixture.backend(["tasks", "list", "--quiet"]).split(
                                        whereSeparator: \.isNewline
                                    ).contains(Substring(fixture.app))
                                )
                                var instances = Set<String>()
                                for index in 0..<2 {
                                    let started = try await operatorKey.success([
                                        "device", "apps", "start", fixture.app, "--detach",
                                    ])
                                    struct Started: Decodable { let status: String }
                                    #expect(
                                        try JSONDecoder().decode(
                                            Started.self,
                                            from: started.stdoutBytes
                                        ).status == "started"
                                    )
                                    let http = try await fixture.waitHTTP(
                                        port: port,
                                        marker: marker
                                    )
                                    #expect(instances.insert(http).inserted)
                                    if index == 0 {
                                        _ = try await viewer.refused(
                                            [
                                                "device", "attach", fixture.app, "--", "/app",
                                                "--marker",
                                            ],
                                            diagnostic: "needs the operator role"
                                        )
                                        let attached = try await operatorKey.success(
                                            [
                                                "device", "attach", fixture.app, "--", "/app",
                                                "--marker",
                                            ],
                                            json: false
                                        )
                                        #expect(
                                            attached.stdout.replacingOccurrences(
                                                of: "\r\n",
                                                with: "\n"
                                            ) == marker
                                        )
                                    }
                                    let running = try await fixture.inventory(viewer)
                                    #expect(
                                        running.count == 1 && running[0].name == fixture.app
                                            && running[0].runningState == "RUNNING"
                                    )
                                    #expect(
                                        try await fixture.backend(["tasks", "list", "--quiet"])
                                            .split(whereSeparator: \.isNewline).contains(
                                                Substring(fixture.app)
                                            )
                                    )
                                    _ = try await viewer.refused(
                                        ["device", "apps", "stop", fixture.app],
                                        diagnostic: "needs the operator role"
                                    )
                                    #expect(try await fixture.http(port: port) == http)
                                    _ = try await operatorKey.success([
                                        "device", "apps", "stop", fixture.app,
                                    ])
                                    #expect(
                                        try await fixture.inventory(owner).first?.runningState
                                            == "STOPPED"
                                    )
                                }
                            } else {
                                let tasks = try await fixture.backend(["tasks", "list"])
                                let stillRunning = tasks.split(separator: "\n").dropFirst().contains
                                { row in
                                    let columns = row.split(whereSeparator: \.isWhitespace)
                                    return columns.first == Substring(fixture.app)
                                        && columns.last == "RUNNING"
                                }
                                #expect(!stillRunning)
                            }
                        }
                        if lifecycle {
                            let foregroundVersion = "4.0.0"
                            let foregroundMarker = "Auth Modes " + foregroundVersion + "\n"
                            try fixture.prepare(
                                project,
                                app: fixture.app,
                                version: foregroundVersion,
                                marker: foregroundMarker
                            )
                            let trustedBefore = try await owner.keys()
                            let value =
                                "ordinary-input-"
                                + UUID().uuidString.replacingOccurrences(of: "-", with: "")
                                .lowercased()
                            let launch = fixture.launch(
                                operatorKey,
                                project: project,
                                chunking: "off",
                                mode: ["--user-args=--stdin-echo"]
                            )
                            try await cli.withProcess(
                                executable: launch.executable,
                                arguments: launch.arguments,
                                environment: launch.environment,
                                mode: .pipes,
                                timeoutSeconds: 60,
                                recording: .privateCommand
                            ) { process in
                                let readyDeadline = ContinuousClock.now.advanced(by: .seconds(30))
                                try await process.write(
                                    Array((value + "\n").utf8),
                                    deadline: readyDeadline
                                )
                                let payload = try await fixture.waitHTTP(
                                    port: port,
                                    marker: foregroundMarker,
                                    input: value
                                )
                                let cliPID = await process.pid
                                #expect(FileManager.default.fileExists(atPath: "/proc/\(cliPID)"))
                                let running = try await fixture.inventory(owner)
                                #expect(
                                    running.count == 1 && running[0].name == fixture.app
                                        && running[0].version == foregroundVersion
                                        && running[0].runningState == "RUNNING"
                                )
                                let tasks = try await fixture.backend(["tasks", "list"])
                                #expect(
                                    tasks.split(separator: "\n").dropFirst().contains { line in
                                        let fields = line.split(whereSeparator: \.isWhitespace)
                                        return fields.first == Substring(fixture.app)
                                            && fields.last == "RUNNING"
                                    }
                                )
                                #expect(try await owner.keys() == trustedBefore)
                                #expect(payload.contains("input:" + value + "\n"))
                                let finishDeadline = ContinuousClock.now.advanced(by: .seconds(30))
                                try await process.write(
                                    Array("quit\n".utf8),
                                    deadline: finishDeadline
                                )
                                try await process.closeStdin()
                                let exit = try await process.wait(deadline: finishDeadline)
                                let out = Data(try await process.stdoutSnapshot())
                                let err = Data(try await process.stderrSnapshot())
                                try AuthModesDirectCLI.requirePublic(out, err)
                                guard !exit.timedOut else {
                                    throw AuthModesDirectCLI.ObservationError.timeout
                                }
                                let output = String(decoding: out, as: UTF8.self)
                                let diagnostic = String(decoding: err, as: UTF8.self)
                                let completed =
                                    exit.isSuccess
                                    && output.contains("Auth Modes accepted input " + value)
                                    && output.contains("Auth Modes stdin complete")
                                    && !(output + diagnostic).contains("stdin not attached")
                                #expect(completed)
                            }
                            let stoppedForeground = try await fixture.inventory(owner)
                            #expect(stoppedForeground.count == 1)
                            #expect(
                                stoppedForeground.first?.name == fixture.app
                                    && stoppedForeground.first?.version == foregroundVersion
                                    && stoppedForeground.first?.runningState == "STOPPED"
                            )
                            let foregroundDigest = try await fixture.imageDigest(
                                app: fixture.app,
                                project: project,
                                version: foregroundVersion,
                                marker: foregroundMarker
                            )
                            #expect(foregroundDigest != previousDigest)
                            previousDigest = foregroundDigest
                            controlMarker = foregroundMarker
                            controlVersion = foregroundVersion
                        }
                        let stranger = try await AuthModesComputer.create(
                            cli: cli,
                            root: agent.root,
                            name: "keyless-caller",
                            address: agent.address
                        )
                        let trusted = try await owner.keys()
                        _ = try await owner.success(["device", "access", "keyless", "on"])
                        try await agent.restartAfterMutation()
                        try await owner.access(shape: "closed", role: "owner", keyless: true)
                        try await stranger.access(shape: "closed", keyless: true)
                        try await agent.requireRegistryListener()
                        try await AuthModesReadiness.wait(for: stranger, allowed: true) {
                            try await agent.requireRunning()
                        }
                        let keylessProject = agent.root.appendingPathComponent(fixture.keylessApp)
                        try FileManager.default.createDirectory(
                            at: keylessProject,
                            withIntermediateDirectories: false
                        )
                        for name in ["app", "Dockerfile"] {
                            try FileManager.default.copyItem(
                                at: project.appendingPathComponent(name),
                                to: keylessProject.appendingPathComponent(name)
                            )
                        }
                        let keylessMarker = "Auth Modes keyless-1.0.0\n"
                        try fixture.prepare(
                            keylessProject,
                            app: fixture.keylessApp,
                            version: "1.0.0",
                            marker: keylessMarker,
                            network: false
                        )
                        try await reserveAppInJournal(fixture.keylessApp)
                        let deployed = try await fixture.deploy(
                            stranger,
                            project: keylessProject,
                            chunking: "off",
                            mode: ["--deploy"]
                        )
                        try deployed.result.requireSuccess()
                        #expect(
                            (deployed.stdout + deployed.stderr).contains("created (not started)")
                        )
                        let current = try await fixture.inventory(owner)
                        #expect(
                            Set(current.map(\.name)) == [fixture.app, fixture.keylessApp]
                                && current.allSatisfy { $0.runningState == "STOPPED" }
                        )
                        #expect(
                            try await !fixture.backend(["tasks", "list", "--quiet"]).split(
                                whereSeparator: \.isNewline
                            ).contains(Substring(fixture.keylessApp))
                        )
                        #expect(try await owner.keys() == trusted)
                        _ = try await fixture.imageDigest(
                            app: fixture.keylessApp,
                            project: keylessProject,
                            version: "1.0.0",
                            marker: keylessMarker
                        )
                        #expect(
                            try await fixture.imageDigest(
                                app: fixture.app,
                                project: project,
                                version: controlVersion,
                                marker: controlMarker
                            ) == previousDigest
                        )
                        _ = try await owner.success([
                            "device", "apps", "remove", fixture.keylessApp, "--force", "--cleanup",
                        ])
                        func startStreamApp() async throws -> String {
                            let reset = try await fixture.deploy(
                                operatorKey,
                                project: project,
                                chunking: "off",
                                mode: ["--deploy"]
                            )
                            try reset.result.requireSuccess()
                            #expect((reset.stdout + reset.stderr).contains("created (not started)"))
                            previousDigest = try await fixture.imageDigest(
                                app: fixture.app,
                                project: project,
                                version: controlVersion,
                                marker: controlMarker
                            )
                            let started = try await operatorKey.success([
                                "device", "apps", "start", fixture.app, "--detach",
                            ])
                            struct StartedForStream: Decodable { let status: String }
                            #expect(
                                try JSONDecoder().decode(
                                    StartedForStream.self,
                                    from: started.stdoutBytes
                                ).status == "started"
                            )
                            let response = try await fixture.waitHTTP(
                                port: port,
                                marker: controlMarker
                            )
                            let running = try await fixture.inventory(owner)
                            try #require(
                                running.count == 1 && running[0].name == fixture.app
                                    && running[0].version == controlVersion
                                    && running[0].runningState == "RUNNING"
                            )
                            return response
                        }
                        var keylessHTTP: String?
                        var streamEnd: (WendyE2EProcessExit, Double, String?)?
                        let state = agent.config.appendingPathComponent("trusted-keys.json")
                        var expectedOff = try #require(
                            try AuthModesJSON.object(String(contentsOf: state, encoding: .utf8))
                                as? [String: Any]
                        )
                        expectedOff["keyless_apps"] = false
                        let expectedOffBytes = try JSONSerialization.data(
                            withJSONObject: expectedOff,
                            options: [.sortedKeys]
                        )
                        if lifecycle {
                            let response = try await startStreamApp()
                            keylessHTTP = response
                            let instance = try #require(
                                response.split(separator: "\n").first { $0.hasPrefix("instance:") }
                            )
                            .dropFirst("instance:".count)
                            try #require(instance.count == 32 && instance.allSatisfy(\.isHexDigit))
                            let evidence =
                                "Auth Modes instance " + instance + " "
                                + controlMarker.trimmingCharacters(in: .newlines)
                            streamEnd = try await AuthModesStreamRevocation.keylessOff(
                                owner: owner,
                                caller: stranger,
                                app: fixture.app,
                                evidence: evidence,
                                agent: agent
                            )
                        } else {
                            _ = try await owner.success(["device", "access", "keyless", "off"])
                            try await agent.restartAfterMutation()
                        }
                        try await owner.access(shape: "closed", role: "owner")
                        try await AuthModesReadiness.wait(for: stranger, allowed: false) {
                            try await agent.requireRunning()
                        }
                        if lifecycle {
                            let survivingResponse = try #require(keylessHTTP)
                            let (ended, seconds, terminalCode) = try #require(streamEnd)
                            let viewer = try #require(streamViewer)
                            for (computer, role) in [
                                (owner, "owner"), (operatorKey, "operator"), (viewer, "viewer"),
                            ] {
                                let output = try await computer.success(["device", "access"])
                                let actual = try JSONDecoder().decode(
                                    AuthModesComputer.Access.self,
                                    from: output.stdoutBytes
                                )
                                try #require(
                                    actual
                                        == AuthModesComputer.Access(
                                            shape: "closed",
                                            yourRole: role,
                                            keylessApps: false
                                        )
                                )
                            }
                            try #require(try await owner.keys() == trusted)
                            let actualState = try AuthModesJSON.object(
                                String(contentsOf: state, encoding: .utf8)
                            )
                            let stateUnchanged =
                                try JSONSerialization.data(
                                    withJSONObject: actualState,
                                    options: [.sortedKeys]
                                ) == expectedOffBytes
                            try #require(stateUnchanged)
                            let refusal = try await stranger.run([
                                "device", "logs", "--read-only", "--app", fixture.app, "--tail",
                                "1",
                                "--no-follow",
                            ])
                            _ = try AuthModesJSON.object(refusal.stderr)
                            struct Refusal: Decodable { let error: AuthModesReadiness.Diagnostic }
                            let error = try JSONDecoder().decode(
                                Refusal.self,
                                from: refusal.stderrBytes
                            ).error
                            let expectedRefusal =
                                refusal.result.status.exitCode == 3 && refusal.stdout.isEmpty
                                && error.code == "device_auth_required" && error.retryable == false
                                && (error.message ?? "").contains(
                                    "does not trust this computer's key"
                                )
                                && (error.message ?? "").contains(stranger.identity.fingerprint)
                            try #require(
                                expectedRefusal,
                                "Fresh keyless reconnect must be an exact nonretryable authorization refusal"
                            )
                            let after = try await fixture.inventory(owner)
                            try #require(
                                after.count == 1 && after[0].name == fixture.app
                                    && after[0].version == controlVersion
                                    && after[0].runningState == "RUNNING"
                            )
                            try #require(
                                try await fixture.waitHTTP(port: port, marker: controlMarker)
                                    == survivingResponse
                            )
                            try #require(
                                try await fixture.imageDigest(
                                    app: fixture.app,
                                    project: project,
                                    version: controlVersion,
                                    marker: controlMarker
                                ) == previousDigest
                            )
                            try JSONSerialization.data(
                                withJSONObject: [
                                    "scope":
                                        "owned app keyless log stream; no registry-transport or physical reboot proof",
                                    "app": fixture.app, "httpResponse": survivingResponse,
                                    "streamPID": ended.pid, "exitCode": ended.code,
                                    "signal": ended.signal,
                                    "timedOut": ended.timedOut, "secondsAfterKeylessOff": seconds,
                                    "terminalCode": terminalCode ?? "clean_eof",
                                    "streamEndBoundSeconds": 15, "exactInstanceObserved": true,
                                    "sameCLILiveBeforeSwitch": true, "freshReconnectRefused": true,
                                    "savedKeysAndRolesUnchanged": true,
                                    "appAndImageUnchanged": true,
                                ],
                                options: [.sortedKeys]
                            ).write(
                                to: artifacts.appendingPathComponent(
                                    "auth-modes-keyless-stream.json"
                                )
                            )
                            print(
                                "Auth keyless app stream ended: exit=\(ended.code), signal=\(ended.signal), timedOut=\(ended.timedOut), secondsAfterOff=\(seconds)"
                            )
                            // Preserve the original post-off operator deployment:
                            // A19's survival proof precedes this ordinary stop and
                            // replacement; A09 follows the newly started instance.
                            _ = try await operatorKey.success([
                                "device", "apps", "stop", fixture.app,
                            ])
                            let stoppedBeforeDeploy = try await fixture.inventory(owner)
                            try #require(
                                stoppedBeforeDeploy.count == 1
                                    && stoppedBeforeDeploy[0].name == fixture.app
                                    && stoppedBeforeDeploy[0].version == controlVersion
                                    && stoppedBeforeDeploy[0].runningState == "STOPPED"
                            )
                            let response = try await startStreamApp()
                            // Test-owned view of the same entry used by the booked
                            // device scenario; no external fixture is loaded.
                            let target = AuthModesLiveFixture(
                                device: agent.address,
                                resource: "test-owned-registry-agent",
                                holder: "explicitly disposable guest",
                                recoveryDirectory: agent.root.path,
                                cloudGRPC: nil,
                                tenant: nil,
                                mdnsInstance: nil,
                                disposableEnrollment: false
                            )
                            try await target.revokeOperatorAppStream(
                                cli,
                                app: fixture.app,
                                artifacts: artifacts,
                                ownerRole: owner.name,
                                operatorRole: operatorKey.name,
                                verifyTarget: { try await agent.requireRunning() },
                                afterRemoval: { try await agent.restartAfterMutation() }
                            )
                            // Removing a computer must preserve the running app,
                            // its exact HTTP instance and independently owned image.
                            #expect(
                                try await fixture.waitHTTP(port: port, marker: controlMarker)
                                    == response
                            )
                            #expect(
                                try await fixture.imageDigest(
                                    app: fixture.app,
                                    project: project,
                                    version: controlVersion,
                                    marker: controlMarker
                                ) == previousDigest
                            )
                            _ = try await owner.success(["device", "apps", "stop", fixture.app])
                            let stopped = try await fixture.inventory(owner)
                            #expect(
                                stopped.count == 1 && stopped[0].name == fixture.app
                                    && stopped[0].version == controlVersion
                                    && stopped[0].runningState == "STOPPED"
                            )
                        }
                        // The lifecycle operator was deliberately removed by A09;
                        // the independent owner performs its normal app cleanup.
                        let cleanupComputer = lifecycle ? owner : operatorKey
                        _ = try await cleanupComputer.success([
                            "device", "apps", "remove", fixture.app, "--force", "--cleanup",
                        ])
                        #expect(try await fixture.inventory(owner).isEmpty)
                        let finalJournal = try #require(
                            try AuthModesJSON.object(
                                String(contentsOf: journalPath, encoding: .utf8)
                            ) as? [String: Any]
                        )
                        try #require(
                            finalJournal["apps"] as? [String] == [fixture.app, fixture.keylessApp]
                        )
                        let receipt: [String: Any] = [
                            "scope":
                                "local filesystem journal with privately deployed apps; no Cloud or physical lifecycle",
                            "device": journalTarget.device, "resource": journalTarget.resource,
                            "apps": [fixture.app, fixture.keylessApp],
                            "unknownFieldsAndBindingPreserved": true,
                            "atomicReplacement": true, "initializedBeforeClosing": true,
                            "appendedBeforeDeployment": true, "journalMode": 0o600,
                        ]
                        try JSONSerialization.data(withJSONObject: receipt, options: [.sortedKeys])
                            .write(
                                to: artifacts.appendingPathComponent(
                                    "auth-modes-local-journal.json"
                                )
                            )
                        if !lifecycle {
                            #expect(
                                try await fixture.backend(["tasks", "list", "--quiet"]).isEmpty
                            )
                        }
                    } catch { failure = error }
                    do {
                        try await fixture.cleanup(
                            initialImages: images,
                            initialContainers: containers
                        )
                    } catch {
                        if failure == nil {
                            failure = error
                        } else {
                            Issue.record(error, "Private app cleanup also failed")
                        }
                    }
                    if let failure { throw failure }
                }
            }
        #endif
    }
}
