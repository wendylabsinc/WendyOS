import Crypto
import Foundation
import Testing

enum BridgeAppState {
    enum Mode: String { case egress, avahi }

    struct Result {
        let network: BridgeAppFixture.Network
        let row: String
        let receipt: String
    }

    enum Failure: Error, CustomStringConvertible {
        case invalidFacts(String)

        var description: String {
            switch self {
            case .invalidFacts(let message): message
            }
        }
    }

    private static func require(_ condition: @autoclosure () -> Bool, _ message: String) throws {
        guard condition() else { throw Failure.invalidFacts(message) }
    }

    private static func sha256(_ text: String) -> String {
        SHA256.hash(data: Data(text.utf8)).map { String(format: "%02x", $0) }.joined()
    }

    static func connectResultLabel(_ value: Int32) -> String { String(value) }

    private static func object(_ value: Any?, _ name: String) throws -> [String: Any] {
        guard let value = value as? [String: Any] else {
            throw Failure.invalidFacts("missing or malformed \(name)")
        }
        return value
    }

    private static func normalized(_ value: Any) throws -> Data {
        try JSONSerialization.data(
            withJSONObject: value,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
    }

    static func evaluate(_ facts: Data, app: String, mode: Mode) throws -> Result {
        let root = try object(JSONSerialization.jsonObject(with: facts), "app-state facts")
        var row = try object(root["row"], "service row")
        let ip = try #require(row["ip"] as? String)
        let gateway = try #require(row["gateway"] as? String)
        let bridge = try #require(row["bridge"] as? String)
        let process = try #require(row["process"] as? [Int])
        try require(
            process.count == 2 && process[0] > 1 && process[1] > 0,
            "invalid app process identity"
        )
        try require(bridge == "wendy-" + String(sha256(app).prefix(8)), "foreign app bridge")

        let marker = "wendy-bridge-internet:" + sha256("wendy-\(app)/\(app)_web/eth0")
        guard let rules = root["rules"] as? String else {
            throw Failure.invalidFacts("missing filter-rule observations")
        }
        let requiredPairs = [
            ("--comment", marker), ("-i", bridge), ("-s", ip + "/32"), ("-j", "ACCEPT"),
        ]
        let grantFound = rules.split(whereSeparator: \.isNewline).contains { line in
            let words = line.split(whereSeparator: \.isWhitespace).map(String.init)
            let pairs = Set(zip(words, words.dropFirst()).map { "\($0.0)\u{0}\($0.1)" })
            return requiredPairs.allSatisfy { pairs.contains("\($0.0)\u{0}\($0.1)") }
        }
        try require(grantFound, "missing bridge egress grant for app address")
        row["grant"] = marker

        let listener = try object(root["listener"], "listener")
        try require(
            listener["address"] as? String == "0.0.0.0"
                && listener["port"] as? Int == 8080
                && (listener["inode"] as? Int ?? 0) > 0
                && (listener["fd"] as? Int ?? -1) >= 0,
            "offline app does not own its expected listener"
        )
        row["listener"] = listener

        if mode == .avahi {
            try require(root["route"] is NSNull, "unexpected endpoint route in Avahi mode")
            let bus = try object(root["bus"], "Avahi bus observation")
            try require(
                bus["isSocket"] as? Bool == true && bus["sameFile"] as? Bool == true,
                "foreign Avahi socket"
            )
            guard let inode = bus["inode"] as? Int, inode > 0 else {
                throw Failure.invalidFacts("invalid Avahi socket inode")
            }
            row["busInode"] = inode
        } else {
            try require(root["bus"] is NSNull, "unexpected Avahi bus in egress mode")
            let routes = root["route"] as? [[String: Any]] ?? []
            try require(routes.count == 1, "unexpected app egress route count")
            let route = routes[0]
            try require(
                route["dev"] as? String == "eth0"
                    && route["gateway"] as? String == gateway
                    && route["prefsrc"] as? String == ip,
                "unexpected app egress route"
            )
            row["endpointRoute"] = route
        }

        let addresses =
            mode == .egress ? ["127.0.0.1", gateway, "192.0.2.1"] : ["127.0.0.1", gateway]
        guard let probes = root["probes"] as? [[String: Any]], probes.count == addresses.count
        else {
            throw Failure.invalidFacts("unexpected refusal probe count")
        }
        for (probe, address) in zip(probes, addresses) {
            try require(
                probe["address"] as? String == address
                    && probe["port"] as? Int == 8080
                    && probe["result"] as? String == "ECONNREFUSED",
                "expected refusal at \(address):8080"
            )
        }
        row["refused"] = addresses
        try require(root["hostListeners"] as? String == "", "unexpected runtime listener")

        guard let digest = root["payloadSHA256"] as? String,
            digest.range(of: #"^[0-9a-f]{64}$"#, options: .regularExpression) != nil
        else { throw Failure.invalidFacts("invalid app payload digest") }
        row["fileSHA256"] = digest

        let rowData = try normalized(row)
        let receiptData = try normalized(["web": row])
        let network = try JSONDecoder().decode(BridgeAppFixture.Network.self, from: rowData)
        return Result(
            network: network,
            row: String(decoding: rowData, as: UTF8.self),
            receipt: String(decoding: receiptData, as: UTF8.self)
        )
    }
}
