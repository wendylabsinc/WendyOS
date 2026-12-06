#if os(Linux) || os(macOS)
    import Crypto
    import Foundation
    import WendyE2ETesting

    enum TelemetryDigestRequest {
        typealias Digest = TelemetryStreamSignals.Digest

        struct Reply: Sendable {
            let body: Data
            let digest: Digest
        }

        static func issue(
            _ cli: WendyE2ESession, app: HTTPAppFixture, instance: String, previous: [Digest]
        ) async throws -> Reply {
            let nonce = UUID().uuidString.lowercased()
            let reply = try await cli.run(
                executable: "curl",
                arguments: ["--disable", "--noproxy", "*", "--no-location", "--silent", "--show-error",
                            "--max-time", "12", "--write-out", "\n%{http_code}",
                            "http://127.0.0.1:\(app.port)/digest/" + nonce],
                timeoutSeconds: 15, requireUTF8: true
            )
            try reply.requireSuccess()
            guard let separator = reply.stdout.lastIndex(of: "\n"),
                  reply.stdout[reply.stdout.index(after: separator)...] == "200" else {
                throw TelemetryStreamSignals.Invalid("Expected HTTP 200 from /digest")
            }
            let body = Data(reply.stdout[..<separator].utf8)
            let measured = try validate(body, app: app.app, instance: instance, nonce: nonce, previous: previous)
            return Reply(body: body, digest: measured)
        }

        static func validate(
            _ bytes: Data, app: String, instance: String, nonce: String, previous: [Digest]
        ) throws -> Digest {
            let object = try WendyFixtureJSON.object(bytes)
            let result = try JSONDecoder().decode(Digest.self, from: bytes)
            let hash = SHA256.hash(data: Data(nonce.utf8)).map { String(format: "%02x", $0) }.joined()
            guard result.app == app, result.instance == instance, result.version == "1.0.0",
                  MCPClient.integer(object["requests"]) == result.requests, result.requests > 0,
                  MCPClient.integer(object["elapsedNs"]) == Int(exactly: result.elapsedNs), result.elapsedNs > 0,
                  result.nonce == nonce, result.ordinal == previous.count + 1, result.digest == hash else {
                throw TelemetryStreamSignals.Invalid("Incorrect response from the serving telemetry app")
            }
            func validID(_ value: String, width: Int) -> Bool {
                value.utf8.count == width && value.utf8.contains { $0 != 48 }
                    && value.utf8.allSatisfy { (48...57).contains($0) || (97...102).contains($0) }
            }
            guard validID(result.traceId, width: 32), validID(result.spanId, width: 16),
                  previous.allSatisfy({ $0.traceId != result.traceId && $0.spanId != result.spanId })
            else { throw TelemetryStreamSignals.Invalid("Invalid or reused trace or span ID") }
            return result
        }
    }
#endif
