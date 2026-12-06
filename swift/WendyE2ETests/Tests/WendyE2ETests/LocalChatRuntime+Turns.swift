#if os(Linux) || os(macOS)
    import Foundation
    import WendyE2ETesting

    extension LocalChatRuntime {
        static func seconds(_ start: ContinuousClock.Instant) -> Double {
            let value = start.duration(to: .now).components
            return Double(value.seconds) + Double(value.attoseconds) / 1e18
        }

        func modelAPI(_ route: String) async throws -> [String: Any] {
            try LocalChatWire.require(
                ["tags", "version", "ps"].contains(route),
                "Unexpected model readiness route"
            )
            let body = directory.appendingPathComponent("api-" + route + ".body")
            let headers = directory.appendingPathComponent("api-" + route + ".headers")
            let arguments =
                try namespaceArguments() + [
                    "--", "/usr/bin/curl", "--silent", "--show-error", "--noproxy", "*",
                    "--http1.1",
                    "--max-time", "2", "--max-filesize", "1048576", "--dump-header", headers.path,
                    "--output", body.path,
                    "--write-out", "%{http_code}", "http://127.0.0.1:11434/api/" + route,
                ]
            let result = try await command("/usr/bin/nsenter", arguments, timeout: 5)
            if result.status.exitCode == 7 { throw ModelConnectionRefused() }
            try result.requireSuccess()
            let status = Int(result.stdout)
            let size =
                (try FileManager.default.attributesOfItem(atPath: body.path)[.size] as? NSNumber)?
                .intValue
            try LocalChatWire.require(
                size != nil && size! <= 1 << 20,
                "Oversized model API response"
            )
            try LocalChatWire.require(
                status == 200,
                "Model API returned HTTP \(result.stdout); original headers/body retained"
            )
            return try LocalChatWire.object(Data(contentsOf: body))
        }

        struct ModelConnectionRefused: Error {}

        func catalog(_ server: Pin) async throws -> [String: Any] {
            let deadline = ContinuousClock.now.advanced(by: .seconds(120))
            while .now < deadline {
                try LocalChatWire.require(
                    try !exited(server),
                    "Real model server exited before catalog admission"
                )
                do { return try await modelAPI("tags") } catch is ModelConnectionRefused {
                    try await Task.sleep(for: .milliseconds(200))
                }
            }
            throw LocalChatWire.Failure(description: "Real model catalog readiness deadline")
        }

        func sealedModel() async throws -> Data {
            let root = roles.appendingPathComponent("server/models")
            let blobs = try LocalChatPreparation.children(root.appendingPathComponent("blobs"))
                .filter {
                    $0.lastPathComponent.hasPrefix("sha256-")
                }.sorted { $0.path < $1.path }
            let paths =
                blobs + [
                    root.appendingPathComponent("manifests/registry.ollama.ai/library/qwen2.5/0.5b")
                ]
            let result = try await checked("/usr/bin/sha256sum", paths.map(\.path))
            return Data(result.stdout.utf8)
        }
    }

#endif
