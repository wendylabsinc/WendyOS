import ArgumentParser
import Foundation
import WendyE2ETesting

#if os(Linux)
    import Glibc
#elseif os(macOS)
    import Darwin
#endif

#if os(Linux) || os(macOS)
    struct SensorLinkAudioFixtureCommand: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "sensorlink-audio-fixture",
            abstract: "Run the hosted Linux SensorLink audio regression fixture.",
            shouldDisplay: false
        )

        func run() async throws {
            let runtime = SensorLinkAudioFixtureRuntime(
                environment: ProcessInfo.processInfo.environment,
                commandPath: CommandLine.arguments[0]
            )
            let operation = Task { try await runtime.execute() }
            let signals = SensorLinkAudioFixtureSignals(operation: operation)
            signals.install()
            defer { signals.stop() }

            var primaryError: (any Error)?
            do {
                try await operation.value
            } catch {
                primaryError = error
            }

            let cleanup = Task.detached { try await runtime.cleanup() }
            var cleanupError: (any Error)?
            do {
                try await cleanup.value
            } catch {
                cleanupError = error
            }

            if let cleanupError {
                if let primaryError {
                    throw SensorLinkAudioFixtureFailure.primaryAndCleanup(
                        String(describing: primaryError),
                        String(describing: cleanupError)
                    )
                }
                throw cleanupError
            }
            if let receivedSignal = signals.receivedSignal {
                throw ExitCode(SensorLinkAudioFixture.signalExitCode(receivedSignal))
            }
            if let primaryError { throw primaryError }
        }
    }

    private final class SensorLinkAudioFixtureSignals: @unchecked Sendable {
        private let operation: Task<Void, any Error>
        private let lock = NSLock()
        private var received: Int32?
        private var sources: [any DispatchSourceSignal] = []

        init(operation: Task<Void, any Error>) {
            self.operation = operation
        }

        func install() {
            #if os(Linux) || os(macOS)
                for number in [SIGINT, SIGTERM] {
                    signal(number, SIG_IGN)
                    let source = DispatchSource.makeSignalSource(signal: number, queue: .global())
                    source.setEventHandler { [self, operation] in
                        record(number)
                        operation.cancel()
                    }
                    source.resume()
                    sources.append(source)
                }
            #endif
        }

        var receivedSignal: Int32? {
            lock.lock()
            defer { lock.unlock() }
            return received
        }

        private func record(_ number: Int32) {
            lock.lock()
            if received == nil { received = number }
            lock.unlock()
        }

        func stop() {
            #if os(Linux) || os(macOS)
                for source in sources { source.cancel() }
                signal(SIGINT, SIG_DFL)
                signal(SIGTERM, SIG_DFL)
            #endif
        }
    }

    private enum SensorLinkAudioFixtureFailure: Error, LocalizedError {
        case refused(String)
        case missingTool(String)
        case commandFailed(String, String)
        case invalidOutput(String)
        case primaryAndCleanup(String, String)

        var errorDescription: String? {
            switch self {
            case .refused(let message): message
            case .missingTool(let name): "required fixture tool is unavailable: \(name)"
            case .commandFailed(let name, let status): "\(name) failed (\(status))"
            case .invalidOutput(let message): message
            case .primaryAndCleanup(let primary, let cleanup):
                "SensorLink audio fixture failed: \(primary); cleanup also failed: \(cleanup)"
            }
        }
    }

    private actor SensorLinkAudioFixtureRuntime {
        private struct State {
            var output: URL?
            var daemonDirectory: URL?
            var daemon: WendyE2ELiveProcess?
            var daemonLog: SensorLinkAudioFixtureLog?
            var daemonDrain: Task<Void, any Error>?
            var createdUser = false
            var loadedModule = false
            var userID: String?
            var groupID: String?
            var sourceRestartLabel: String?
        }

        private let environment: [String: String]
        private let commandPath: String
        private var state = State()

        init(environment: [String: String], commandPath: String) {
            self.environment = environment
            self.commandPath = URL(fileURLWithPath: commandPath).standardizedFileURL.path
        }

        func execute() async throws {
            try preflight()
            let session = try await WendyE2ESession.begin(for: .current)
            // The session is stored only after the authorization checks; all later
            // commands use the same local recorder and process ownership boundary.
            self.activeSession = session
            guard try await !preflightEntryExists(session: session, database: "passwd"),
                try await !preflightEntryExists(session: session, database: "group"),
                !pathExists(URL(fileURLWithPath: "/sys/module/snd_aloop"))
            else {
                throw SensorLinkAudioFixtureFailure.refused(
                    "Refusing to reuse an existing wendy account/group or snd-aloop module."
                )
            }
            try Task.checkCancellation()
            let output = try createOutputDirectory()
            state.output = output

            try Task.checkCancellation()
            let repository = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
            let builds = try SensorLinkAudioPreparation.prepare(
                repository: repository,
                output: output
            )
            guard let go = SensorLinkAudioPreparation.executable(named: "go") else {
                throw SensorLinkAudioPreparation.Failure.missingTool("go")
            }
            for build in builds {
                let log = output.appendingPathComponent("\(build.name)-build.log")
                let result = try await run(
                    session: session,
                    command: [go.path] + build.arguments,
                    timeout: 600,
                    log: log
                )
                try SensorLinkAudioPreparation.printLog(log)
                guard result.status.isSuccess else {
                    throw SensorLinkAudioFixtureFailure.commandFailed(
                        "go \(build.arguments.joined(separator: " "))",
                        String(describing: result.status)
                    )
                }
            }
            try await prepareHost(session: session, output: output)
            try await startPipeWire(session: session, output: output)
            try await enumerateDevices(session: session, output: output)
            try await runAudioCases(session: session, output: output)
            try await runSourceRestart(session: session, output: output)
        }

        private var activeSession: WendyE2ESession?

        func cleanup() async throws {
            guard let session = activeSession, let output = state.output else { return }
            var failures: [String] = []

            if let userID = state.userID {
                _ = try? await runRoot(
                    session: session,
                    timeout: 3,
                    command: ["pkill", "-TERM", "-u", userID],
                    log: "cleanup-user-term.log",
                    requireSuccess: false
                )
                for attempt in 0..<30 {
                    let probe = try? await runRoot(
                        session: session,
                        timeout: 3,
                        command: ["pgrep", "-u", userID],
                        log: "cleanup-user-probe-\(attempt).log",
                        requireSuccess: false
                    )
                    if probe?.status.exitCode == 1 { break }
                    try? await Task.sleep(for: .milliseconds(100))
                }
                let remaining = try? await runRoot(
                    session: session,
                    timeout: 3,
                    command: ["pgrep", "-u", userID],
                    log: "cleanup-user-final-probe.log",
                    requireSuccess: false
                )
                if remaining?.status.exitCode == 0 {
                    do {
                        _ = try await runRoot(
                            session: session,
                            timeout: 3,
                            command: ["pkill", "-KILL", "-u", userID],
                            log: "cleanup-user-kill.log"
                        )
                    } catch { failures.append(String(describing: error)) }
                    var stopped = false
                    for attempt in 0..<30 {
                        let probe = try? await runRoot(
                            session: session,
                            timeout: 3,
                            command: ["pgrep", "-u", userID],
                            log: "cleanup-user-kill-probe-\(attempt).log",
                            requireSuccess: false
                        )
                        if probe?.status.exitCode == 1 {
                            stopped = true
                            break
                        }
                        try? await Task.sleep(for: .milliseconds(100))
                    }
                    if !stopped {
                        failures.append("fixture-user processes remained after forced cleanup")
                    }
                } else if remaining?.status.exitCode != 1 {
                    failures.append("could not establish whether fixture-user processes exited")
                }
            }

            if let daemon = state.daemon {
                var exited = false
                for _ in 0..<30 {
                    do {
                        _ = try await daemon.wait(deadline: .now.advanced(by: .milliseconds(10)))
                        exited = true
                        break
                    } catch WendyE2ELiveProcessError.deadlineExceeded {
                        try? await Task.sleep(for: .milliseconds(100))
                    } catch {
                        failures.append("PipeWire exit observation failed: \(error)")
                        break
                    }
                }
                if !exited {
                    do { try await daemon.cleanup() } catch {
                        failures.append("PipeWire cleanup failed: \(error)")
                    }
                }
                if let drain = state.daemonDrain {
                    drain.cancel()
                    do { try await drain.value } catch is CancellationError {
                        // Cancellation is expected if cleanup had to close the stream.
                    } catch {
                        failures.append("PipeWire output drain failed: \(error)")
                    }
                }
            }
            if let log = state.daemonLog {
                do { try await log.close() } catch {
                    failures.append("PipeWire log close failed: \(error)")
                }
            }

            if let directory = state.daemonDirectory {
                do {
                    _ = try await runRoot(
                        session: session,
                        timeout: 5,
                        command: ["rm", "-rf", "--", directory.path],
                        log: "cleanup-runtime-directory.log"
                    )
                } catch { failures.append(String(describing: error)) }
            }

            if let label = state.sourceRestartLabel,
                pathExists(output.appendingPathComponent("source-restart-started"))
            {
                do {
                    _ = try await runRoot(
                        session: session,
                        timeout: 5,
                        command: [
                            "env", "GITHUB_ACTIONS=true", "RUNNER_ENVIRONMENT=github-hosted",
                            commandPath, "lite-camera-cleanup", "--label", "\(label):camera",
                        ],
                        log: "cleanup-source-camera.log"
                    )
                } catch { failures.append(String(describing: error)) }
            }

            if state.loadedModule {
                do {
                    _ = try await runRoot(
                        session: session,
                        timeout: 5,
                        command: ["modprobe", "-r", "snd-aloop"],
                        log: "cleanup-module.log"
                    )
                    if pathExists(URL(fileURLWithPath: "/sys/module/snd_aloop")) {
                        failures.append("snd-aloop remained loaded after cleanup")
                    }
                } catch { failures.append(String(describing: error)) }
            }

            if state.createdUser {
                do {
                    _ = try await runRoot(
                        session: session,
                        timeout: 5,
                        command: ["userdel", "wendy"],
                        log: "cleanup-user.log"
                    )
                    let group = try await run(
                        session: session,
                        command: ["getent", "group", "wendy"],
                        timeout: 3,
                        log: output.appendingPathComponent("cleanup-group-query.log")
                    )
                    if group.status.exitCode == 0 {
                        let currentID = group.stdout.split(
                            separator: ":",
                            omittingEmptySubsequences: false
                        )
                        .dropFirst(2).first.map(String.init)
                        guard
                            SensorLinkAudioFixture.shouldRemoveGroup(
                                createdByFixture: state.createdUser,
                                currentGroupID: currentID,
                                originalGroupID: state.groupID
                            )
                        else {
                            throw SensorLinkAudioFixtureFailure.invalidOutput(
                                "Refusing to remove a replacement wendy group."
                            )
                        }
                        _ = try await runRoot(
                            session: session,
                            timeout: 5,
                            command: ["groupdel", "wendy"],
                            log: "cleanup-group.log"
                        )
                    } else if group.status.exitCode != 2 {
                        throw SensorLinkAudioFixtureFailure.commandFailed(
                            "getent group wendy",
                            String(describing: group.status)
                        )
                    }
                } catch { failures.append(String(describing: error)) }
            }

            do { try removeTestBinaries(in: output) } catch {
                failures.append(String(describing: error))
            }
            print("SensorLink audio fixture logs: \(output.path)")
            activeSession = nil

            if !failures.isEmpty {
                throw SensorLinkAudioFixtureFailure.invalidOutput(failures.joined(separator: "\n"))
            }
        }

        private func preflight() throws {
            guard
                SensorLinkAudioFixture.hostIsAuthorized(
                    environment: environment,
                    isLinux: SensorLinkAudioPreparation.isLinux,
                    effectiveUID: SensorLinkAudioPreparation.effectiveUID
                )
            else {
                throw SensorLinkAudioFixtureFailure.refused(
                    "SensorLink kernel audio fixture requires the disposable GitHub-hosted Linux runner."
                )
            }
            for name in SensorLinkAudioFixture.requiredTools {
                guard SensorLinkAudioPreparation.executable(named: name) != nil else {
                    throw SensorLinkAudioFixtureFailure.missingTool(name)
                }
            }
            guard FileManager.default.currentDirectoryPath.hasSuffix("/WendyOS") else {
                throw SensorLinkAudioFixtureFailure.refused(
                    "run the audio fixture from the WendyOS checkout"
                )
            }
        }

        private func createOutputDirectory() throws -> URL {
            guard let runnerTemp = environment["RUNNER_TEMP"], runnerTemp.hasPrefix("/") else {
                throw SensorLinkAudioFixtureFailure.refused(
                    "RUNNER_TEMP must be an absolute directory"
                )
            }
            let parent = URL(fileURLWithPath: runnerTemp, isDirectory: true).standardizedFileURL
            guard isRealDirectory(parent), parent.resolvingSymlinksInPath() == parent else {
                throw SensorLinkAudioFixtureFailure.refused("RUNNER_TEMP must be a real directory")
            }
            for _ in 0..<8 {
                let output = parent.appendingPathComponent(
                    "wendy-sensorlink-audio.\(UUID().uuidString.lowercased())",
                    isDirectory: true
                )
                if mkdir(output.path, 0o700) == 0 { return output }
                guard errno == EEXIST else {
                    throw SensorLinkAudioFixtureFailure.invalidOutput(
                        "could not create fixture output directory"
                    )
                }
            }
            throw SensorLinkAudioFixtureFailure.invalidOutput(
                "could not reserve a unique fixture output directory"
            )
        }

        private func prepareHost(session: WendyE2ESession, output: URL) async throws {
            _ = try await runRoot(
                session: session,
                timeout: 5,
                command: [
                    "useradd", "--system", "--no-create-home", "--user-group", "--groups", "audio",
                    "--shell", "/usr/sbin/nologin", "wendy",
                ],
                log: "useradd.log"
            )
            state.createdUser = true
            let uid = try await run(
                session: session,
                command: ["id", "-u", "wendy"],
                timeout: 3,
                log: output.appendingPathComponent("user-id.log")
            )
            let gid = try await run(
                session: session,
                command: ["id", "-g", "wendy"],
                timeout: 3,
                log: output.appendingPathComponent("group-id.log")
            )
            guard uid.status.isSuccess, gid.status.isSuccess,
                let uidText = positiveDecimal(uid.stdout), let gidText = positiveDecimal(gid.stdout)
            else {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "could not resolve fixture account identity"
                )
            }
            state.userID = uidText
            state.groupID = gidText

            _ = try await runRoot(
                session: session,
                timeout: 5,
                command: ["modprobe", "snd-aloop", "id=Loopback", "pcm_substreams=8"],
                log: "modprobe.log"
            )
            state.loadedModule = true
            _ = try await runRoot(
                session: session,
                timeout: 5,
                command: ["udevadm", "settle"],
                log: "udevadm.log"
            )
        }

        private func startPipeWire(session: WendyE2ESession, output: URL) async throws {
            guard let uid = state.userID, let gid = state.groupID else {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "fixture account identity is missing"
                )
            }
            let directory = URL(
                fileURLWithPath: "/tmp/wendy-sensorlink-pipewire.\(UUID().uuidString.lowercased())",
                isDirectory: true
            )
            guard mkdir(directory.path, 0o700) == 0 else {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "could not create private PipeWire directory"
                )
            }
            state.daemonDirectory = directory

            let runtime = directory.appendingPathComponent("runtime", isDirectory: true)
            let configDirectory = directory.appendingPathComponent(
                "config/pipewire/pipewire.conf.d",
                isDirectory: true
            )
            try FileManager.default.createDirectory(
                at: configDirectory,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
            try FileManager.default.createDirectory(
                at: runtime,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let config = """
                context.objects = [
                  { factory = adapter
                    args = {
                      factory.name = api.alsa.pcm.source
                      node.name = wendy-regression-unused-side
                      node.description = "Loopback unused capture side"
                      media.class = Audio/Source
                      api.alsa.path = "hw:Loopback,0,7"
                      audio.format = S16LE
                      audio.rate = 48000
                      audio.channels = 1
                      audio.position = [ MONO ]
                    }
                  }
                ]
                """
            try writeExclusive(
                Data(config.utf8),
                to: configDirectory.appendingPathComponent("90-loopback-fixture.conf")
            )
            _ = try await runRoot(
                session: session,
                timeout: 5,
                command: ["install", "-d", "-m", "700", "-o", uid, "-g", gid, runtime.path],
                log: "runtime-owner.log"
            )
            _ = try await runRoot(
                session: session,
                timeout: 5,
                command: ["chown", "-R", "\(uid):\(gid)", directory.path],
                log: "daemon-owner.log"
            )

            let daemonLog = try SensorLinkAudioFixtureLog(
                url: output.appendingPathComponent("pipewire.log")
            )
            state.daemonLog = daemonLog
            let daemon = try await session.startProcess(
                executable: "sudo",
                arguments: [
                    "-n", "-u", "wendy", "env",
                    "XDG_CONFIG_HOME=\(directory.path)/config",
                    "XDG_RUNTIME_DIR=\(runtime.path)",
                    "PIPEWIRE_RUNTIME_DIR=\(runtime.path)", "pipewire",
                ],
                mode: .mergedPipes,
                capture: .streaming,
                timeoutSeconds: 1_500,
                terminationGraceSeconds: 2,
                transcriptLimit: 256 * 1024,
                recording: .privateCommand
            )
            state.daemon = daemon
            let drain = Task {
                let deadline = ContinuousClock.now.advanced(by: .seconds(1_500))
                while let bytes = try await daemon.readStdout(deadline: deadline) {
                    try await daemonLog.append(bytes)
                }
            }
            state.daemonDrain = drain

            let socket = runtime.appendingPathComponent("pipewire-0")
            let startupDeadline = ContinuousClock.now.advanced(by: .seconds(15))
            var ready = false
            while ContinuousClock.now < startupDeadline {
                try Task.checkCancellation()
                if isSocket(socket) {
                    let dump = try await runRoot(
                        session: session,
                        timeout: 2,
                        command: [
                            "env", "PIPEWIRE_RUNTIME_DIR=\(runtime.path)",
                            "XDG_RUNTIME_DIR=\(runtime.path)", "pw-dump",
                        ],
                        log: "pw-dump-command.log",
                        requireSuccess: false
                    )
                    try replaceOwned(
                        Data(dump.stdout.utf8),
                        at: output.appendingPathComponent("pw-dump.json")
                    )
                    try appendLog(dump.stderr, to: output.appendingPathComponent("pw-dump.log"))
                    if dump.status.isSuccess {
                        ready = true
                        break
                    }
                }
                do {
                    _ = try await daemon.wait(deadline: .now.advanced(by: .milliseconds(10)))
                    if let drain = state.daemonDrain { try await drain.value }
                    let text = try await daemonLog.contents()
                    FileHandle.standardError.write(Data(text.utf8))
                    throw SensorLinkAudioFixtureFailure.commandFailed(
                        "PipeWire startup",
                        "owned launcher exited before its socket was ready"
                    )
                } catch WendyE2ELiveProcessError.deadlineExceeded {
                    try await Task.sleep(for: .milliseconds(100))
                }
            }
            if !ready {
                let pipewire = try await daemonLog.contents()
                FileHandle.standardOutput.write(Data(pipewire.utf8))
                if let dump = try? String(
                    contentsOf: output.appendingPathComponent("pw-dump.log"),
                    encoding: .utf8
                ) {
                    FileHandle.standardError.write(Data(dump.utf8))
                }
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "Private PipeWire session did not become ready within its bounded startup window."
                )
            }
            print("Private PipeWire graph is ready")
        }

        private func enumerateDevices(session: WendyE2ESession, output: URL) async throws {
            for (command, name) in [("arecord", "arecord-list.log"), ("aplay", "aplay-list.log")] {
                _ = try await runRoot(
                    session: session,
                    timeout: 3,
                    command: [command, "-l"],
                    log: name
                )
            }
        }

        private func runAudioCases(session: WendyE2ESession, output: URL) async throws {
            guard let runtime = state.daemonDirectory?.appendingPathComponent("runtime") else {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "PipeWire runtime directory is missing"
                )
            }
            for testCase in SensorLinkAudioFixture.cases {
                let environment = [
                    "GITHUB_ACTIONS=true", "RUNNER_ENVIRONMENT=github-hosted",
                    "WENDY_SENSORLINK_AUDIO_LOOPBACK=1",
                    "WENDY_TEST_PIPEWIRE_RUNTIME=\(runtime.path)",
                ]
                _ = try await runRoot(
                    session: session,
                    timeout: 90,
                    command: ["env"] + environment + [
                        commandPath, "sensorlink-audio-run", "--binary",
                        output.appendingPathComponent(testCase.binary).path,
                        "--test-name", testCase.testName,
                        "--log", output.appendingPathComponent("\(testCase.logName).log").path,
                        "--output-directory", output.path,
                    ] + testCase.arguments,
                    log: "\(testCase.binary)-launcher.log"
                )
            }
        }

        private func runSourceRestart(session: WendyE2ESession, output: URL) async throws {
            let label =
                "ci-lite-\(UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased().prefix(12))"
            state.sourceRestartLabel = label
            let preparation = try await run(
                session: session,
                command: [
                    commandPath, "source-restart-loopback", "--camera-label", label,
                    "--output-directory", output.path,
                ],
                timeout: 600,
                log: output.appendingPathComponent("source-restart-prepare.log")
            )
            guard preparation.status.isSuccess else {
                try SensorLinkAudioPreparation.printLog(
                    output.appendingPathComponent("source-restart-prepare.log")
                )
                throw SensorLinkAudioFixtureFailure.commandFailed(
                    "source-restart-loopback preparation",
                    String(describing: preparation.status)
                )
            }
            let path =
                ProcessInfo.processInfo.environment["PATH"]
                ?? "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
            _ = try await runRoot(
                session: session,
                timeout: 600,
                command: [
                    "env", "PATH=\(path)", "GITHUB_ACTIONS=true",
                    "RUNNER_ENVIRONMENT=github-hosted", "WENDY_SOURCE_RESTART_LOOPBACK=1",
                    "WENDY_TEST_SOURCE_RESTART_LABEL=\(label)", commandPath,
                    "source-restart-loopback", "--camera-label", label,
                    "--output-directory", output.path, "--execute-tests",
                ],
                log: "source-restart-run.log"
            )
        }

        private func runRoot(
            session: WendyE2ESession,
            timeout: Int,
            command: [String],
            log: String,
            requireSuccess: Bool = true
        ) async throws -> WendyE2EShellResult {
            let result = try await run(
                session: session,
                command: ["sudo", "-n", "timeout", "--kill-after=1s", "\(timeout)s"] + command,
                timeout: timeout + 15,
                log: outputURL(log)
            )
            if requireSuccess && !result.status.isSuccess {
                try SensorLinkAudioPreparation.printLog(outputURL(log))
                throw SensorLinkAudioFixtureFailure.commandFailed(
                    log,
                    String(describing: result.status)
                )
            }
            return result
        }

        private func run(
            session: WendyE2ESession,
            command: [String],
            timeout: Int,
            log: URL
        ) async throws -> WendyE2EShellResult {
            guard let executable = command.first else {
                throw SensorLinkAudioFixtureFailure.invalidOutput("empty command")
            }
            let result = try await session.run(
                executable: executable,
                arguments: Array(command.dropFirst()),
                timeoutSeconds: timeout,
                recording: .privateCommand
            )
            try appendLog(result.stdout + result.stderr, to: log)
            return result
        }

        private func outputURL(_ name: String) -> URL {
            state.output!.appendingPathComponent(name)
        }

        private func preflightEntryExists(
            session: WendyE2ESession,
            database: String
        ) async throws -> Bool {
            let result = try await run(
                session: session,
                command: ["getent", database, "wendy"],
                timeout: 3,
                log: outputURL("getent-\(database)-wendy.log")
            )
            if result.status.exitCode == 0 { return true }
            if result.status.exitCode == 2 { return false }
            throw SensorLinkAudioFixtureFailure.commandFailed(
                "getent \(database) wendy",
                String(describing: result.status)
            )
        }

        private func isRealDirectory(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFDIR
        }

        private func isSocket(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 && (info.st_mode & S_IFMT) == S_IFSOCK
        }

        private func pathExists(_ url: URL) -> Bool {
            var info = stat()
            return lstat(url.path, &info) == 0 || errno != ENOENT
        }

        private func writeExclusive(_ data: Data, to url: URL) throws {
            let fd = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o644)
            guard fd >= 0 else {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "refusing existing or linked artifact \(url.lastPathComponent)"
                )
            }
            defer { _ = close(fd) }
            try data.withUnsafeBytes { bytes in
                guard let base = bytes.baseAddress else { return }
                var offset = 0
                while offset < bytes.count {
                    let count = write(fd, base.advanced(by: offset), bytes.count - offset)
                    if count < 0 && errno == EINTR { continue }
                    guard count > 0 else {
                        throw SensorLinkAudioFixtureFailure.invalidOutput(
                            "could not write \(url.lastPathComponent)"
                        )
                    }
                    offset += count
                }
            }
        }

        private func replaceOwned(_ data: Data, at url: URL) throws {
            var info = stat()
            if lstat(url.path, &info) == 0 {
                guard (info.st_mode & S_IFMT) == S_IFREG,
                    (info.st_mode & 0o777) == 0o644,
                    unlink(url.path) == 0
                else {
                    throw SensorLinkAudioFixtureFailure.invalidOutput(
                        "refusing unsafe log replacement"
                    )
                }
            } else if errno != ENOENT {
                throw SensorLinkAudioFixtureFailure.invalidOutput(
                    "could not inspect replaceable log"
                )
            }
            try writeExclusive(data, to: url)
        }

        private func appendLog(_ text: String, to url: URL) throws {
            let fd = open(url.path, O_WRONLY | O_CREAT | O_APPEND | O_NOFOLLOW, 0o644)
            guard fd >= 0 else {
                throw SensorLinkAudioFixtureFailure.invalidOutput("could not append log")
            }
            defer { _ = close(fd) }
            let data = Data(text.utf8)
            try data.withUnsafeBytes { bytes in
                guard let base = bytes.baseAddress else { return }
                var offset = 0
                while offset < bytes.count {
                    let count = write(fd, base.advanced(by: offset), bytes.count - offset)
                    if count < 0 && errno == EINTR { continue }
                    guard count > 0 else {
                        throw SensorLinkAudioFixtureFailure.invalidOutput("could not append log")
                    }
                    offset += count
                }
            }
        }

        private func removeTestBinaries(in output: URL) throws {
            for name in [
                "services.test", "pipewire-only.test", "crossed-microphones.test",
                "lite-microphone.test", "lite-combined-budget.test", "lite-wrong-channel.test",
                "lite-no-pcm.test",
            ] {
                let file = output.appendingPathComponent(name)
                var info = stat()
                if lstat(file.path, &info) == 0 {
                    guard (info.st_mode & S_IFMT) == S_IFREG,
                        unlink(file.path) == 0
                    else {
                        throw SensorLinkAudioFixtureFailure.invalidOutput(
                            "could not remove owned test binary \(name)"
                        )
                    }
                } else if errno != ENOENT {
                    throw SensorLinkAudioFixtureFailure.invalidOutput(
                        "could not inspect owned test binary \(name)"
                    )
                }
            }
        }

        private func positiveDecimal(_ value: String) -> String? {
            let trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty, trimmed.allSatisfy(\.isNumber), trimmed != "0" else {
                return nil
            }
            return trimmed
        }
    }

    private actor SensorLinkAudioFixtureLog {
        private let handle: FileHandle
        private let url: URL

        init(url: URL) throws {
            let descriptor = open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o644)
            guard descriptor >= 0 else {
                throw SensorLinkAudioFixtureFailure.invalidOutput("could not create PipeWire log")
            }
            handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
            self.url = url
        }

        func append(_ bytes: [UInt8]) throws {
            try handle.write(contentsOf: Data(bytes))
        }

        func contents() throws -> String {
            try handle.synchronize()
            return try String(contentsOf: url, encoding: .utf8)
        }

        func close() throws { try handle.close() }
    }

    enum SensorLinkAudioFixture {
        static let requiredTools = [
            "go", "sudo", "modprobe", "pipewire", "pw-dump", "aplay", "arecord",
            "timeout", "getent", "id", "udevadm", "useradd", "userdel", "groupdel",
            "pkill", "pgrep", "install", "chown", "rm", "env",
        ]

        struct TestCase: Sendable, Equatable {
            let binary: String
            let testName: String
            let logName: String
            let arguments: [String]
        }

        static let cases = [
            TestCase(
                binary: "services.test",
                testName: "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                logName: "normal",
                arguments: []
            ),
            TestCase(
                binary: "pipewire-only.test",
                testName: "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                logName: "pipewire-only",
                arguments: [
                    "--expect-failure", "--expected-diagnostic",
                    "live SensorLink recording could not start:",
                ]
            ),
            TestCase(
                binary: "crossed-microphones.test",
                testName: "TestSensorLinkMicrophonesRecordKernelLoopbackWithLivePipeWire",
                logName: "crossed-microphones",
                arguments: [
                    "--expect-failure", "--expected-diagnostic",
                    "kernel recording crossed microphone identities", "--expected-diagnostic",
                    "kernel recording did not preserve exact microphone PCM",
                ]
            ),
            TestCase(
                binary: "lite-microphone.test",
                testName: "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                logName: "lite-microphone",
                arguments: []
            ),
            TestCase(
                binary: "lite-combined-budget.test",
                testName: "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                logName: "lite-combined-budget",
                arguments: [
                    "--expect-failure", "--expected-diagnostic",
                    "Lite microphone ended before kernel capture became live:",
                ]
            ),
            TestCase(
                binary: "lite-wrong-channel.test",
                testName: "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                logName: "lite-wrong-channel",
                arguments: [
                    "--expect-failure", "--expected-diagnostic",
                    "Lite microphone did not deliver to its kernel playback writer",
                ]
            ),
            TestCase(
                binary: "lite-no-pcm.test",
                testName: "TestLiteMicrophoneDeliversPCMThroughAuthenticatedKernelLoopback",
                logName: "lite-no-pcm",
                arguments: [
                    "--expect-failure", "--expected-diagnostic",
                    "kernel microphone consumer did not record two seconds",
                    "--expected-diagnostic",
                    "kernel microphone did not preserve fresh authenticated PCM",
                ]
            ),
        ]

        static func hostIsAuthorized(
            environment: [String: String],
            isLinux: Bool,
            effectiveUID: UInt32
        ) -> Bool {
            environment["GITHUB_ACTIONS"] == "true"
                && environment["RUNNER_ENVIRONMENT"] == "github-hosted"
                && isLinux && effectiveUID != 0
        }

        static func boundedRootArguments(timeout: Int, command: [String]) -> [String] {
            ["-n", "timeout", "--kill-after=1s", "\(timeout)s"] + command
        }

        static func shouldRemoveGroup(
            createdByFixture: Bool,
            currentGroupID: String?,
            originalGroupID: String?
        ) -> Bool {
            createdByFixture && currentGroupID != nil && currentGroupID == originalGroupID
        }

        static func signalExitCode(_ signal: Int32) -> Int32 {
            128 + signal
        }
    }
#else
    struct SensorLinkAudioFixtureCommand: AsyncParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "sensorlink-audio-fixture",
            abstract: "Run the hosted Linux SensorLink audio regression fixture.",
            shouldDisplay: false
        )

        func run() async throws { throw ExitCode(2) }
    }
#endif
