#if os(macOS) || os(Linux)
    import Foundation

    extension WendyE2ESession {
        /// Local POSIX observation. Provisioned SSH has a separate capability
        /// so local filesystem consumers do not mistake it for local storage.
        public nonisolated var supportsConnectionObservation: Bool {
            machine.isLocal && machine.os == .current
                && [env["HOME"], workingDirectory].allSatisfy {
                    guard let path = $0 else { return false }
                    return path.hasPrefix("/") && !path.contains("$")
                }
        }

        /// Probe the normal CLI bin pair once per session. An explicit override
        /// is strict; absent capabilities in an older/unprovisioned pair return false.
        public func supportsProvisionedConnectionObservation() async throws -> Bool {
            guard !machine.isLocal, machine.os != .windows else { return false }
            if admittedConnectionObserverTool != nil { return true }
            let override =
                env["WENDY_E2E_OBSERVER_TOOLS_DIR"]
                ?? ProcessInfo.processInfo.environment["WENDY_E2E_OBSERVER_TOOLS_DIR"]
            guard
                let tools = override ?? env["WENDY_E2E_CLI_BIN_DIR"]
                    ?? WendyE2EEnvironment.cliBinDirectory
            else { return false }
            guard tools.hasPrefix("/"), !tools.contains("$"), !tools.utf8.contains(0) else {
                if override != nil { throw WendyConnectionObservationFailure.invalidRequest }
                return false
            }
            let probe = try await startSSHTransport(
                executable: "/bin/sh",
                arguments: [
                    "-c",
                    #"""
                    if [ -x "$1/swift-e2e-testing" ] && [ -x "$1/wendy-e2e-process" ]; then
                        identity=$("$1/swift-e2e-testing" _observe-connections --capability 2>/dev/null) || identity=
                        if [ "$identity" = "$2" ]; then
                            "$1/wendy-e2e-process" --exec-environment 0 /usr/bin/true >/dev/null 2>&1 || exit 79
                            printf '%s\n' "$identity"
                        fi
                    fi
                    """#, "observer-probe", tools, WendyConnectionObservationOutcome.capability,
                ],
                configurationFile: ProcessInfo.processInfo.environment["WENDY_E2E_SSH_CONFIG"],
                timeoutSeconds: 10
            )
            do {
                try await probe.closeStdin()
                var bytes: [UInt8] = []
                let deadline = ContinuousClock.now.advanced(by: .seconds(8))
                while let chunk = try await probe.readStdout(deadline: deadline) {
                    guard bytes.count + chunk.count <= 64 * 1024 else {
                        throw WendyConnectionObservationFailure.invalidReply
                    }
                    bytes += chunk
                }
                let exit = try await probe.wait(deadline: deadline)
                guard exit.isSuccess, try await probe.stderrSnapshot().isEmpty else {
                    throw WendyConnectionObservationFailure.transport(
                        code: exit.code,
                        signal: exit.signal,
                        timedOut: exit.timedOut
                    )
                }
                if bytes == Array((WendyConnectionObservationOutcome.capability + "\n").utf8) {
                    admittedConnectionObserverTool = tools + "/swift-e2e-testing"
                    return true
                }
                if override != nil { throw WendyConnectionObservationFailure.unavailable }
                return false
            } catch {
                do { try await probe.cleanup() } catch let cleanup {
                    throw WendyE2EProcessScopeFailure(primary: error, cleanup: cleanup)
                }
                throw error
            }
        }

        /// Runs with closed stdin, split output and a ten-second child deadline.
        /// The returned machine remains this CLI session, including its coverage
        /// environment. Snapshot/listener artifacts are written on that same host.
        public func runObservingConnections(
            executable: String,
            arguments: [String],
            savedDefault: Bool = false
        ) async throws -> WendyE2EShellResult {
            let supported: Bool
            if machine.isLocal {
                supported = supportsConnectionObservation
            } else {
                supported = try await supportsProvisionedConnectionObservation()
            }
            guard supported,
                [env["HOME"], workingDirectory].allSatisfy({
                    $0?.hasPrefix("/") == true && $0?.contains("$") == false
                }), let home = env["HOME"], let workingDirectory
            else {
                throw WendyE2EConnectionObservationError.unsupportedSession
            }
            if !machine.isLocal {
                return try await runRemoteConnectionObservation(
                    executable: executable,
                    arguments: arguments,
                    savedDefault: savedDefault
                )
            }
            try await prepareConnectionObservationWorkspace()
            let primary = try WendyE2ETCPConnectionObserver()
            defer { primary.close() }
            let secondary = savedDefault ? try WendyE2ETCPConnectionObserver() : nil
            defer { secondary?.close() }
            let root = URL(fileURLWithPath: workingDirectory, isDirectory: true)
            if let secondary {
                let configURL = URL(fileURLWithPath: home).appendingPathComponent(
                    ".wendy/config.json"
                )
                let snapshot = root.appendingPathComponent("before-config/config.json")
                let original = try Data(contentsOf: configURL)
                guard try Data(contentsOf: snapshot) == original,
                    var config = try JSONSerialization.jsonObject(with: original) as? [String: Any]
                else { throw WendyE2EConnectionObservationError.invalidSnapshot }
                guard !Self.observationTruthy(config["auth"]) else {
                    throw WendyE2EConnectionObservationError.authenticatedSavedDefault
                }
                config["defaultDevice"] = secondary.endpoint
                let bytes = try JSONSerialization.data(withJSONObject: config)
                try bytes.write(to: configURL)
                try bytes.write(to: snapshot)
            }
            let entries = [
                "HOME", "PATH", "TMPDIR", "GOCOVERDIR",
                "WENDY_CONFIG_DIR=\(home)/.wendy", "WENDY_ANALYTICS=false",
                "WENDY_NO_UPDATE_CHECK=1", "WENDY_SECRET_STORE=file", "CI=1", "NO_COLOR=1",
            ]
            let args = arguments.map {
                $0.replacingOccurrences(of: "127.0.0.1:1", with: primary.endpoint)
            }
            func finish() throws {
                var counts = [
                    "positiveControl": primary.positiveControl, "connections": try primary.drain(),
                ]
                if let secondary {
                    counts["defaultPositiveControl"] = secondary.positiveControl
                    counts["defaultConnections"] = try secondary.drain()
                }
                try JSONSerialization.data(withJSONObject: counts).write(
                    to: root.appendingPathComponent("network-observation.json")
                )
            }
            let result: WendyE2EShellResult
            do {
                result = try await run(
                    executable: Self.ownedRunnerURL().path,
                    arguments: ["--exec-environment", String(entries.count)] + entries + [
                        executable
                    ] + args,
                    timeoutSeconds: 10
                )
            } catch {
                do { try finish() } catch let cleanup {
                    throw WendyE2EProcessScopeFailure(primary: error, cleanup: cleanup)
                }
                throw error
            }
            try finish()
            let exit = result.status.exitCode ?? (256 - Int(result.status.terminationSignal ?? 0))
            try Data(String(exit).utf8).write(to: root.appendingPathComponent("cli-exit"))
            return result
        }

        private func runRemoteConnectionObservation(
            executable: String,
            arguments: [String],
            savedDefault: Bool
        ) async throws -> WendyE2EShellResult {
            guard let tool = admittedConnectionObserverTool,
                !executable.isEmpty, !executable.hasPrefix("-"),
                ([executable] + arguments).allSatisfy({ !$0.utf8.contains(0) })
            else { throw WendyConnectionObservationFailure.invalidRequest }
            let request = try JSONEncoder().encode(
                WendyConnectionObservationRequest(
                    executable: executable,
                    arguments: arguments,
                    savedDefault: savedDefault
                )
            )
            guard request.count <= WendyConnectionObservationOutcome.limit else {
                throw WendyConnectionObservationFailure.invalidRequest
            }
            let process = try await startSSHTransport(
                executable: tool,
                arguments: ["_observe-connections"],
                configurationFile: ProcessInfo.processInfo.environment["WENDY_E2E_SSH_CONFIG"],
                timeoutSeconds: 30,
                transcriptLimit: WendyConnectionObservationOutcome.limit
            )
            do {
                let deadline = ContinuousClock.now.advanced(by: .seconds(25))
                try await process.write(Array(request), deadline: deadline)
                try await process.closeStdin()
                var bytes = Data()
                while let chunk = try await process.readStdout(deadline: deadline) {
                    guard bytes.count + chunk.count <= WendyConnectionObservationOutcome.limit
                    else {
                        throw WendyConnectionObservationFailure.invalidReply
                    }
                    bytes.append(contentsOf: chunk)
                }
                let exit = try await process.wait(deadline: deadline)
                guard exit.isSuccess, try await process.stderrSnapshot().isEmpty else {
                    throw WendyConnectionObservationFailure.transport(
                        code: exit.code,
                        signal: exit.signal,
                        timedOut: exit.timedOut
                    )
                }
                let outcome: WendyConnectionObservationOutcome
                do {
                    outcome = try JSONDecoder().decode(
                        WendyConnectionObservationOutcome.self,
                        from: bytes
                    )
                } catch { throw WendyConnectionObservationFailure.invalidReply }
                return try outcome.result(machine: machine)
            } catch {
                do { try await process.cleanup() } catch let cleanup {
                    throw WendyE2EProcessScopeFailure(primary: error, cleanup: cleanup)
                }
                throw error
            }
        }

        private nonisolated static func observationTruthy(_ value: Any?) -> Bool {
            guard let value, !(value is NSNull) else { return false }
            if let object = value as? [String: Any] { return !object.isEmpty }
            if let array = value as? [Any] { return !array.isEmpty }
            if let string = value as? String { return !string.isEmpty }
            if let number = value as? NSNumber { return number.doubleValue != 0 }
            return true
        }
    }
#endif
