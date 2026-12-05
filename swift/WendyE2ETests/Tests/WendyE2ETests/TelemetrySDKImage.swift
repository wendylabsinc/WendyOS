import Foundation
import Testing
import WendyE2ETesting

#if canImport(Crypto)
    import Crypto
#endif

/// The SDK fixture must listen on the managed Agent's configured loopback port.
struct TelemetrySDKImage: Sendable {
    private static let image = "localhost/e2e-telemetry-sdk:1.45.2"
    private static let archiveSHA256 = "4e6c15ae013aff152ea9972f6b44ea1605a6b0364c33ef250cb0d2bb7be1daec"
    private let token = UUID().uuidString.lowercased()

    static func receiver(
        port: UInt16, environment: [String], descriptors: Set<String>, ipv4: String, ipv6: String
    ) throws -> [String: String] {
        guard port >= 1024, port != 50051,
              environment.filter({ $0.hasPrefix("WENDY_OTEL_PORT=") }) == ["WENDY_OTEL_PORT=\(port)"] else {
            throw TelemetryStreamSignals.Invalid("Incorrect managed OTLP port configuration")
        }
        var sockets: [String: String] = [:]
        for (family, table, loopback) in [
            ("tcp", ipv4, "0100007F"), ("tcp6", ipv6, "00000000000000000000000001000000"),
        ] {
            let lines = table.split(separator: "\n")
            guard lines.first?.contains("local_address") == true else {
                throw TelemetryStreamSignals.Invalid("Missing " + family + " listener table")
            }
            for row in lines.dropFirst() {
                let fields = row.split(whereSeparator: \.isWhitespace)
                guard fields.count >= 10 else { throw TelemetryStreamSignals.Invalid("Truncated TCP row") }
                let local = fields[1].split(separator: ":")
                guard local.count == 2, let number = UInt16(local[1], radix: 16) else {
                    throw TelemetryStreamSignals.Invalid("Invalid local socket address")
                }
                guard fields[3] == "0A", number == port else { continue }
                guard local[0] == loopback, descriptors.contains("socket:[\(fields[9])]") else {
                    throw TelemetryStreamSignals.Invalid("Foreign OTLP receiver listener")
                }
                sockets[family] = String(fields[9])
            }
        }
        guard sockets["tcp"] != nil else { throw TelemetryStreamSignals.Invalid("Missing IPv4 OTLP listener") }
        return sockets
    }

    #if canImport(Crypto)
        static func verifyArchive(_ payload: Data) throws {
            let digest = SHA256.hash(data: payload).map { String(format: "%02x", $0) }.joined()
            guard digest == archiveSHA256 else { throw TelemetryStreamSignals.Invalid("Wrong SDK image archive") }
        }
    #endif

    #if os(Linux)
        private static func ctr(_ cli: WendyE2ESession, _ arguments: [String], seconds: Int = 5) async throws -> [String] {
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"] + arguments,
                timeoutSeconds: seconds, requireUTF8: true
            )
            try result.requireSuccess()
            return result.stdout.split(separator: "\n").map(String.init)
        }

        private func baselineFile(_ cli: WendyE2ESession) throws -> URL {
            let home = try #require(cli.env["HOME"])
            try #require(home.hasPrefix("/") && home != "/")
            return URL(fileURLWithPath: home).appendingPathComponent("sdk-image-" + token + ".json")
        }

        private func verifyReceiver(_ cli: WendyE2ESession) async throws {
            let run = try #require(WendyE2EEnvironment.runDirectory)
            let bin = try #require(WendyE2EEnvironment.agentBinDirectory)
            let pid = try #require(Int32(try MediaEpisodeFixture.text(run + "/managed-agent/pid")))
            let birth = try MediaEpisodeFixture.identity(pid)
            try await HTTPAppFixture.verifyManagedAgent(cli, ["verify", run, bin])
            try #require(try MediaEpisodeFixture.sameFile("/proc/\(pid)/exe", bin + "/wendy-agent"))
            let port = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_TELEMETRY_GRPC_PORT"].flatMap(UInt16.init))
            var descriptors: Set<String> = []
            for entry in try MediaEpisodeFixture.children("/proc/\(pid)/fd") {
                do { descriptors.insert(try FileManager.default.destinationOfSymbolicLink(atPath: entry)) }
                catch where MediaEpisodeFixture.missing(error) {}
            }
            let sockets = try Self.receiver(
                port: port, environment: MediaEpisodeFixture.args("/proc/\(pid)/environ"), descriptors: descriptors,
                ipv4: MediaEpisodeFixture.text("/proc/net/tcp"), ipv6: MediaEpisodeFixture.text("/proc/net/tcp6")
            )
            try #require(try MediaEpisodeFixture.identity(pid) == birth)
            let inodes = sockets.sorted { $0.key < $1.key }.map { "\($0.key)=\($0.value)" }.joined(separator: ", ")
            let message = "Verified managed OTLP 127.0.0.1:\(port) PID \(pid) start \(birth.birth) socket inodes \(inodes)"
            try await cli.sh("printf '%s\\n' " + HTTPAppFixture.quote(message))
        }

        func prepare(_ cli: WendyE2ESession) async throws {
            try await verifyReceiver(cli)
            let path = try #require(ProcessInfo.processInfo.environment["WENDY_E2E_TELEMETRY_SDK_ARCHIVE"])
            let archive = URL(fileURLWithPath: path)
            try #require(path.hasPrefix("/") && archive.resolvingSymlinksInPath().path == path)
            let kinds = ["tasks", "containers", "images"]
            var baseline: [String: [String]] = [:]
            for kind in kinds { baseline[kind] = try await Self.ctr(cli, [kind, "ls", "-q"]).sorted() }
            let images = try #require(baseline["images"])
            try #require(!images.contains(Self.image))

            // Import the bytes that were hashed even if the source path changes.
            let payload = try AppsFixtureFiles.withDirectory(cli, path: archive.deletingLastPathComponent().path) { directory in
                try directory.read(archive.lastPathComponent, limit: 31_148_544)
            }
            try Self.verifyArchive(payload)
            let receipt = try baselineFile(cli)
            let staged = receipt.deletingLastPathComponent().appendingPathComponent("sdk-image-" + token + ".tar")
            try payload.write(to: staged, options: .withoutOverwriting)
            do {
                try JSONEncoder().encode(baseline).write(to: receipt, options: .withoutOverwriting)
                _ = try await Self.ctr(cli, ["images", "import", "--local", "--no-unpack", staged.path], seconds: 60)
            } catch {
                try? FileManager.default.removeItem(at: staged)
                throw error
            }
            try FileManager.default.removeItem(at: staged)
            let imported = try await Self.ctr(cli, ["images", "ls", "-q"])
            try #require(imported.sorted() == (images + [Self.image]).sorted())
        }

        func clean(_ cli: WendyE2ESession) async throws {
            let receipt = try baselineFile(cli)
            guard FileManager.default.fileExists(atPath: receipt.path) else { return }
            try await HTTPAppFixture.verifyManagedAgent(cli, ["runtime"])
            let baseline = try JSONDecoder().decode([String: [String]].self, from: Data(contentsOf: receipt))
            try #require(Set(baseline.keys) == ["tasks", "containers", "images"])
            try #require(baseline["images"]?.contains(Self.image) == false)
            if try await Self.ctr(cli, ["images", "ls", "-q"]).contains(Self.image) {
                _ = try await Self.ctr(cli, ["images", "rm", Self.image])
            }
            for (kind, expected) in baseline {
                let remaining = try await Self.ctr(cli, [kind, "ls", "-q"])
                try #require(remaining.sorted() == expected)
            }
            try FileManager.default.removeItem(at: receipt)
        }
    #endif
}
