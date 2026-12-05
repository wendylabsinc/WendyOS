import Foundation
import Testing

@Suite
struct BridgeAppRuntimeControlTests {
    private let nonce = "9f0e2ba6-77d9-4ad0-92c6-11f8c529804d"
    private let digest = String(repeating: "a", count: 64)

    private func row(_ nonce: String, peer: String = "192.0.2.1", bytes: Int = 65_537) -> String {
        #"{"nonce":"\#(nonce)","peer":"\#(peer)","bytes":\#(bytes),"sha256":"\#(digest)"}"#
    }

    @Test
    func `generates the RFC 4122 UUIDv5 withdrawal challenge`() throws {
        let namespace = try #require(UUID(uuidString: "6ba7b810-9dad-11d1-80b4-00c04fd430c8"))
        #expect(
            BridgeAppRuntime.uuid5(namespace: namespace, name: "www.example.com").uuidString
                .lowercased()
                == "2ed6657d-e927-568b-95e1-2665a8aea6a2"
        )
    }

    @Test
    func `parses only complete private containerd task rows`() throws {
        #expect(try BridgeAppRuntime.taskNames("TASK PID STATUS\n") == [])
        #expect(
            try BridgeAppRuntime.taskNames("TASK PID STATUS\nbridge-app_web 42 RUNNING\n")
                == ["bridge-app_web"]
        )
        #expect(throws: BridgeAppRuntime.Failure.self) {
            try BridgeAppRuntime.taskNames("TASK PID STATUS\nbridge-app_web invalid RUNNING\n")
        }
        #expect(throws: BridgeAppRuntime.Failure.self) {
            try BridgeAppRuntime.taskNames("TASK PID STATUS\nmalformed row\n")
        }
    }

    @Test
    func `process cleanup compares PID and birth time`() throws {
        try BridgeAppRuntime.requireRetiredProcessIdentity([42, 100], current: nil, label: "test")
        try BridgeAppRuntime.requireRetiredProcessIdentity(
            [42, 100],
            current: [42, 101],
            label: "test"
        )
        #expect(throws: BridgeAppRuntime.Failure.self) {
            try BridgeAppRuntime.requireRetiredProcessIdentity(
                [42, 100],
                current: [42, 100],
                label: "test"
            )
        }
    }

    @Test
    func `accepts only exact ordered matching request receipts`() throws {
        let after = BridgeAppRuntime.uuid5(
            namespace: try #require(UUID(uuidString: nonce)),
            name: "after withdrawal"
        )
        .uuidString.lowercased()
        try BridgeAppRuntime.verifyJournal(
            "\(row("unrelated"))\n\(row(nonce))\n\(row(after))\n",
            challenges: [nonce, after],
            source: "192.0.2.1",
            expectedDigest: digest
        )
    }

    @Test(arguments: [
        "wrong peer", "wrong size", "extra field", "reversed", "missing", "missing nonce",
        "malformed JSON",
    ])
    func `rejects altered or incomplete request receipts`(_ mutation: String) throws {
        let after = BridgeAppRuntime.uuid5(
            namespace: try #require(UUID(uuidString: nonce)),
            name: "after withdrawal"
        )
        .uuidString.lowercased()
        let records: String
        switch mutation {
        case "wrong peer": records = row(nonce, peer: "192.0.2.9")
        case "wrong size": records = row(nonce, bytes: 65_536)
        case "extra field": records = row(nonce).dropLast() + #", "extra": true}"#
        case "reversed": records = "\(row(after))\n\(row(nonce))"
        case "missing": records = row(nonce)
        case "missing nonce":
            records = #"{"peer":"192.0.2.1","bytes":65537,"sha256":"\#(digest)"}"#
        default: records = "{invalid}"
        }
        do {
            try BridgeAppRuntime.verifyJournal(
                records,
                challenges: [nonce, after],
                source: "192.0.2.1",
                expectedDigest: digest
            )
            Issue.record("accepted \(mutation) receipt")
        } catch BridgeAppRuntime.Failure.invalidState {
            // Expected: the historical Python verifier fails this condition.
        }
    }
}
