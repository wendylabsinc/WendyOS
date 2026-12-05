import Crypto
import Foundation
import Testing

@Suite
struct BridgeAppStateControlTests {
    private let app = "bridge-control"
    private let payload = Data("observer control".utf8)
    private let listener: [String: Any] = [
        "address": "0.0.0.0", "port": 8080, "inode": 102, "fd": 7,
    ]
    private let route: [String: Any] = [
        "dev": "eth0", "gateway": "10.1.0.1", "prefsrc": "10.1.0.2",
    ]

    private func digest(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    private func canonical(_ value: Any) throws -> Data {
        try JSONSerialization.data(
            withJSONObject: value,
            options: [.sortedKeys, .withoutEscapingSlashes]
        )
    }

    private func facts(
        mode: BridgeAppState.Mode,
        listenerResult: String = "ECONNREFUSED"
    ) throws -> Data {
        let ip = "10.1.0.2"
        let gateway = "10.1.0.1"
        let bridge = "wendy-" + String(digest(Data(app.utf8)).prefix(8))
        let marker = "wendy-bridge-internet:" + digest(Data("wendy-\(app)/\(app)_web/eth0".utf8))
        let rule = "-A WENDY-BRIDGE-INTERNET -i \(bridge) -s \(ip)/32 --comment \(marker) -j ACCEPT"
        let addresses =
            mode == .egress ? ["127.0.0.1", gateway, "192.0.2.1"] : ["127.0.0.1", gateway]
        let probes: [[String: Any]] = addresses.map {
            ["address": $0, "port": 8080, "result": listenerResult]
        }
        let row: [String: Any] = [
            "process": [42, 100], "shim": [40, 90], "netns": "net:[55]",
            "ip": ip, "gateway": gateway, "subnet": "10.1.0.0/28",
            "veth": "vethabc", "ifindex": 21, "bridge": bridge,
        ]
        let bus: Any =
            mode == .avahi
            ? ["isSocket": true, "sameFile": true, "inode": 777] as [String: Any]
            : NSNull()
        let endpointRoute: Any = mode == .egress ? [route] as [[String: Any]] : NSNull()
        return try JSONSerialization.data(withJSONObject: [
            "row": row,
            "rules": rule,
            "listener": listener,
            "bus": bus,
            "route": endpointRoute,
            "probes": probes,
            "hostListeners": "",
            "payloadSHA256": digest(payload),
        ])
    }

    @Test
    func `records the egress receipt and exact refused endpoints`() throws {
        let result = try BridgeAppState.evaluate(facts(mode: .egress), app: app, mode: .egress)
        let row = try #require(
            JSONSerialization.jsonObject(with: Data(result.row.utf8)) as? [String: Any]
        )
        let receipt = try #require(
            JSONSerialization.jsonObject(with: Data(result.receipt.utf8)) as? [String: Any]
        )
        let saved = try #require(receipt["web"] as? [String: Any])
        #expect(try canonical(saved) == canonical(row))
        #expect(try canonical(saved["listener"]!) == canonical(listener))
        #expect(saved["fileSHA256"] as? String == digest(payload))
        #expect(saved["refused"] as? [String] == ["127.0.0.1", "10.1.0.1", "192.0.2.1"])
        #expect(
            saved["endpointRoute"] as? [String: String] == [
                "dev": "eth0", "gateway": "10.1.0.1", "prefsrc": "10.1.0.2",
            ]
        )
        #expect(saved["busInode"] == nil)
        #expect(row["fileSHA256"] as? String == saved["fileSHA256"] as? String)
        #expect(result.network.ip == "10.1.0.2")
    }

    @Test
    func `records the Avahi socket inode and omits the endpoint route`() throws {
        let result = try BridgeAppState.evaluate(facts(mode: .avahi), app: app, mode: .avahi)
        let receipt = try #require(
            JSONSerialization.jsonObject(with: Data(result.receipt.utf8)) as? [String: Any]
        )
        let saved = try #require(receipt["web"] as? [String: Any])
        #expect(saved["busInode"] as? Int == 777)
        #expect(saved["endpointRoute"] == nil)
        #expect(
            try canonical(saved)
                == canonical(JSONSerialization.jsonObject(with: Data(result.row.utf8)))
        )
        #expect(try canonical(saved["listener"]!) == canonical(listener))
        #expect(saved["refused"] as? [String] == ["127.0.0.1", "10.1.0.1"])
        #expect(saved["fileSHA256"] as? String == digest(payload))
    }

    @Test
    func `serializes a successful connect result like the original observer`() throws {
        #expect(BridgeAppState.connectResultLabel(0) == "0")
        do {
            _ = try BridgeAppState.evaluate(
                facts(mode: .egress, listenerResult: BridgeAppState.connectResultLabel(0)),
                app: app,
                mode: .egress
            )
            Issue.record("Successful connection unexpectedly counted as a refusal")
        } catch BridgeAppState.Failure.invalidFacts {
            #expect(true)
        }
    }

    @Test
    func `rejects a published listener before creating a receipt`() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("bridge-app-state-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: directory) }
        let receipt = directory.appendingPathComponent("network.json")
        do {
            let result = try BridgeAppState.evaluate(
                facts(mode: .egress, listenerResult: "CONNECTED"),
                app: app,
                mode: .egress
            )
            try Data(result.receipt.utf8).write(to: receipt)
            Issue.record("Published listener unexpectedly produced a receipt")
        } catch BridgeAppState.Failure.invalidFacts {
            #expect(!FileManager.default.fileExists(atPath: receipt.path))
        }
    }
}
