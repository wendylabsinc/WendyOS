#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        import Glibc
    #elseif os(macOS)
        import Darwin
    #endif

    extension LocalChatRuntime {
        func startProvider() async throws {
            try await openNamespace()
            let seal = try await sealedModel()
            modelSeal = seal
            try seal.write(to: directory.appendingPathComponent("sealed-model.before"))
            let captureProcess = try await role("capture", label: "capture", timeout: 500)
            guard
                let tcpdump = ["/usr/bin/tcpdump", "/usr/sbin/tcpdump"].first(
                    where: FileManager.default.isExecutableFile(atPath:)
                )
            else {
                throw LocalChatWire.Failure(description: "Qualified tcpdump is unavailable")
            }
            let capture = try await pin(captureProcess, executable: tcpdump, uid: 0)
            providerCapture = capture
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            while true {
                let bytes = try await captureProcess.stdoutSnapshot()
                if String(decoding: bytes, as: UTF8.self).contains("listening on lo") { break }
                try LocalChatWire.require(
                    try !exited(capture),
                    "Packet capture exited before admission"
                )
                try LocalChatWire.require(.now < deadline, "Packet capture readiness deadline")
                try await Task.sleep(for: .milliseconds(50))
            }
            let serverProcess = try await role("server", label: "server", timeout: 500)
            let server = try await pin(
                serverProcess,
                executable: roles.appendingPathComponent("server/bin/ollama").path,
                uid: 45191
            )
            providerServer = server
            let tags = try await catalog(server)
            try save("tags.json", tags)
            let models = try LocalChatWire.objects(tags["models"])
            try LocalChatWire.require(
                models.count == 1 && models[0]["name"] as? String == Self.model
                    && models[0]["digest"] as? String == LocalChatPreparation.modelDigest,
                "Unexpected real CPU model catalog"
            )
            let version = try await modelAPI("version")
            try save("version.json", version)
            try LocalChatWire.require(
                version["version"] as? String == "0.40.13",
                "Unexpected Ollama version"
            )
        }

        func startJSON(
            prompt: String,
            workspaceRead: Bool = false
        ) async throws -> LocalChatGeneration {
            let start = ContinuousClock.now
            let process = try await role(
                "client",
                label: kind.rawValue,
                prompt: prompt,
                workspaceRead: workspaceRead,
                // 180 seconds to first text/completion, plus the operator's
                // separate ten-second cancellation grace if interrupted late.
                timeout: 190
            )
            let client = try await pin(
                process,
                executable: roles.appendingPathComponent("client/bin/wendy").path,
                uid: 45192
            )
            return LocalChatGeneration(
                runtime: self,
                process: process,
                client: client,
                directory: directory,
                label: kind.rawValue,
                workspaceRead: workspaceRead,
                start: start
            )
        }

        func openComposer() async throws -> LocalChatComposer {
            let process = try await role("client", label: "interactive", interactive: true)
            _ = try await pin(
                process,
                executable: roles.appendingPathComponent("client/bin/wendy").path,
                uid: 45192
            )
            return try LocalChatComposer(process: process, directory: directory)
        }

        func observeWire(prompt: String, interrupted: Bool) async throws -> Data {
            wireParser = { capture in
                try LocalChatWire.observe(
                    capture,
                    prompt: prompt,
                    interrupted: interrupted,
                    gunzip: LocalChatWire.gunzip
                )
            }
            return try await awaitWire()
        }

        func observeWorkspaceRead(
            prompt: String,
            value: String
        ) async throws -> LocalChatWire.WorkspaceRead {
            let events = try Data(contentsOf: directory.appendingPathComponent("read.stdout"))
            wireParser = { capture in
                let decoded = try events.split(separator: 10).map {
                    try LocalChatWire.object(Data($0))
                }
                return try JSONEncoder().encode(
                    LocalChatWire.workspaceRead(
                        capture: capture,
                        events: decoded,
                        prompt: prompt,
                        value: value,
                        gunzip: LocalChatWire.gunzip
                    )
                )
            }
            let data = try await awaitWire()
            return try JSONDecoder().decode(LocalChatWire.WorkspaceRead.self, from: data)
        }

        func awaitWire() async throws -> Data {
            guard let parser = wireParser, let capture = providerCapture else {
                throw LocalChatWire.Failure(description: "Provider capture was not started")
            }
            let deadline = ContinuousClock.now.advanced(by: .seconds(5))
            var failures: [String] = []
            while true {
                try LocalChatWire.require(
                    try !exited(capture),
                    "Capture exited before delivery drain"
                )
                do {
                    let result = try parser(
                        Data(contentsOf: directory.appendingPathComponent("loopback.pcap"))
                    )
                    try result.write(to: directory.appendingPathComponent("drain.json"))
                    try result.write(to: directory.appendingPathComponent("wire.json"))
                    observedWire = result
                    return result
                } catch {
                    failures.append(String(describing: error))
                    try save("delivery-errors.json", Array(failures.suffix(100)))
                    guard .now < deadline else { throw error }
                    try await Task.sleep(for: .milliseconds(50))
                }
            }
        }

        func finishProvider() async throws {
            guard let server = providerServer, let capture = providerCapture, let seal = modelSeal,
                let observed = observedWire, let parser = wireParser
            else { throw LocalChatWire.Failure(description: "Provider observation is incomplete") }
            let loaded = try await modelAPI("ps")
            try save("loaded.json", loaded)
            let active = try LocalChatWire.objects(loaded["models"])
            try LocalChatWire.require(
                active.count == 1 && active[0]["name"] as? String == Self.model
                    && active[0]["digest"] as? String == LocalChatPreparation.modelDigest
                    && active[0]["size_vram"] as? Int == 0
                    && active[0]["context_length"] as? Int == 32768,
                "Real model is not running on the qualified CPU context"
            )
            try await stop(server, with: SIGTERM, label: "server")
            try await stop(capture, with: SIGINT, label: "capture", grace: 8)
            let modelLog = Data(try await server.launcher.stdoutSnapshot())
            let captureLog = Data(try await capture.launcher.stdoutSnapshot())
            try modelLog.write(to: directory.appendingPathComponent("ollama.log"))
            try captureLog.write(to: directory.appendingPathComponent("tcpdump.log"))
            try LocalChatWire.require(
                !String(decoding: modelLog, as: UTF8.self).lowercased().contains(
                    "truncating input prompt"
                ),
                "Actual model truncated the prompt"
            )
            try LocalChatWire.require(
                String(decoding: captureLog, as: UTF8.self).contains("0 packets dropped by kernel"),
                "Capture dropped actual model packets"
            )
            let final = try parser(
                Data(contentsOf: directory.appendingPathComponent("loopback.pcap"))
            )
            try LocalChatWire.require(
                try LocalChatWire.same(LocalChatWire.object(final), LocalChatWire.object(observed)),
                "Final provider capture changed after observation"
            )
            try final.write(to: directory.appendingPathComponent("wire.json"))
            let after = try await sealedModel()
            try after.write(to: directory.appendingPathComponent("sealed-model.after"))
            try LocalChatWire.require(after == seal, "Real generation modified its sealed model")
            let listeners = try await inside("/usr/bin/ss", ["-Hltn"])
            try LocalChatWire.require(
                listeners.stdout.isEmpty,
                "Private model/service listener survived"
            )
            let processes = try await inside("/usr/bin/ps", ["-eo", "pid,ppid,comm"])
            try Data(processes.stdout.utf8).write(
                to: directory.appendingPathComponent("processes.after")
            )
            let rows = processes.stdout.split(separator: "\n").dropFirst().map {
                $0.split(whereSeparator: { $0.isWhitespace })
            }
            let holder = String(URL(fileURLWithPath: runner).lastPathComponent.prefix(15))
            try LocalChatWire.require(
                rows.count == 2
                    && rows.allSatisfy { row in
                        row.count == 3
                            && ((row[0] == "1" && row[2] == Substring(holder))
                                || (row[1] == "0" && row[2] == "ps"))
                    },
                "Unexpected process survived in the private chat namespace"
            )
            let project = roles.appendingPathComponent("client/project").path
            let entries = try await insideMount(
                "/usr/bin/find",
                [project, "-mindepth", "1", "-maxdepth", "1", "-printf", "%f\n"]
            )
            if kind == .read {
                try LocalChatWire.require(
                    entries.stdout == "fixture.txt\n",
                    "Workspace contents changed"
                )
                let metadata = try await insideMount(
                    "/usr/bin/stat",
                    ["-c", "%F:%u:%a:%h", project + "/fixture.txt"]
                )
                try LocalChatWire.require(
                    metadata.stdout == "regular file:0:444:1\n",
                    "Workspace type/owner/mode/link count changed"
                )
                try await insideMount(
                    "/usr/bin/cmp",
                    [
                        directory.appendingPathComponent("expected-value").path,
                        project + "/fixture.txt",
                    ]
                )
            } else {
                try LocalChatWire.require(
                    entries.stdout.isEmpty,
                    "Local generation wrote into its immutable project"
                )
            }
            try await stopUnit()
            try await exportNative(requireClient: true)
        }
    }

#endif
