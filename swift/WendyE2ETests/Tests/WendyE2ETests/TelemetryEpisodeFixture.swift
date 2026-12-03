import Foundation
import Testing
import WendyE2ETesting

struct TelemetryEpisodeFixture {
    struct Episode: Decodable {
        let id, name, state: String
        let sources: [String]?
        let campaign_name, trigger_reason: String?
    }

    struct Inventory: Decodable {
        let episodes, in_progress: [Episode]
    }

    let name: String

    init(name: String = "e2e-telemetry-" + UUID().uuidString.lowercased()) {
        self.name = name
    }

    func command(_ args: String) throws -> String {
        let port = try #require(Self.port)
        return "wendy --device 127.0.0.1:\(port) --json data \(args)"
    }

    func json<T: Decodable & Sendable>(_ cli: WendyE2ESession, _ args: String) async throws -> T {
        try await cli.sh(command(args)) { result in
            try result.requireSuccess()
            return try JSONDecoder().decode(T.self, from: Data(result.stdout.utf8))
        }
    }

    private static var port: UInt16? {
        let parts = WendyE2EEnvironment.deviceAddress?.split(separator: ":")
        guard let parts, parts.count == 2, parts[0] == "127.0.0.1",
              let port = UInt16(parts[1]), port > 0, port < UInt16.max else { return nil }
        return port
    }
}
