#if os(macOS) || os(Linux)
    import Foundation

    extension WendyE2ESession {
        /// Native observation is local to the CLI host. Remote and Windows callers
        /// retain their on-session backend until that transport is qualified.
        public nonisolated var supportsConnectionObservation: Bool {
            machine.isLocal && machine.os == .current
                && [env["HOME"], workingDirectory].allSatisfy {
                    guard let path = $0 else { return false }
                    return path.hasPrefix("/") && !path.contains("$")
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
            guard supportsConnectionObservation, let home = env["HOME"], let workingDirectory else {
                throw WendyE2EConnectionObservationError.unsupportedSession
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
