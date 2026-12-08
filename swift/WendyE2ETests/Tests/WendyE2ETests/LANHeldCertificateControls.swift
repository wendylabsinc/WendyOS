import Foundation
import Testing
import WendyE2ETesting

#if os(macOS) || os(Linux)
    struct LANHeldCertificateControls {
        enum Check: CaseIterable, Sendable {
            case valid, expired, notYetValid, renewalMargin, socket, timeout, configOverride,
                callerHome
        }
        @Test(arguments: Check.allCases)
        func checksOnlyTheIsolatedHeldCertificate(_ check: Check) async throws {
            let fm = FileManager.default
            let root = fm.temporaryDirectory.appendingPathComponent(UUID().uuidString)
            try fm.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? fm.removeItem(at: root) }
            let home = root.appendingPathComponent(check == .callerHome ? "caller" : "cli/home")
            let dir = home.appendingPathComponent(".wendy")
            try fm.createDirectory(at: dir, withIntermediateDirectories: true)
            let config = dir.appendingPathComponent("config.json")
            try await WendyE2ESession.with(.current) { cli in
                let cert = root.appendingPathComponent("leaf.pem")
                let key = root.appendingPathComponent("key.pem")
                let generation = try await cli.run(
                    executable: "openssl",
                    arguments: [
                        "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                        "-subj", "/CN=e2e-disposable", "-keyout", key.path, "-out", cert.path,
                    ],
                    timeoutSeconds: 10,
                    recording: .privateCommand
                )
                try generation.requireSuccess()
                let held: [String: Any] = [
                    "pemCertificate": try String(contentsOf: cert, encoding: .utf8),
                    "pemPrivateKey": try String(contentsOf: key, encoding: .utf8),
                    "principalUri": "synthetic",
                    "organizationId": 0, "userId": "operator", "assetId": "fixture",
                    "pemCertificateChain": ["test-chain"],
                ]
                var inputCert = held
                inputCert["futureCredential"] = "synthetic-private-marker"
                let input: [String: Any] = [
                    "currentContext": "fixture",
                    "devicePins": ["fixture.local": ["principal": "fixture"]],
                    "unknownTopLevelSecret": "synthetic-private-marker",
                    "auth": [
                        [
                            "name": "fixture", "cloudGRPC": "unused.invalid:443",
                            "refreshToken": "synthetic-private-marker",
                            "dpopPrivateKey": "synthetic-private-marker",
                            "registryPrivateKey": "synthetic-private-marker",
                            "pkiEndpoint": "synthetic-private-marker",
                            "serviceAccount": "synthetic-private-marker",
                            "oauthIssuer": "synthetic-private-marker",
                            "apiKey": "synthetic-private-marker", "certificates": [inputCert],
                        ]
                    ],
                ]
                let original = try JSONSerialization.data(withJSONObject: input)
                try original.write(to: config, options: .withoutOverwriting)
                let offset: TimeInterval =
                    switch check {
                    case .expired: 172800
                    case .notYetValid: -86400
                    case .renewalMargin: 86400 - 1200
                    default: 0
                    }
                let at = Date().addingTimeInterval(offset)
                let early = [.socket, .timeout, .configOverride, .callerHome].contains(check)
                for timeout in check == .timeout ? ["", "0", "301", "invalid"] : ["300"] {
                    var rejection: String?
                    do {
                        try await LANHeldCertificate.prepare(
                            cli,
                            home: home,
                            override: check == .configOverride ? root.path : dir.path,
                            socket: check == .socket ? "/unrelated.sock" : nil,
                            timeout: timeout,
                            now: { at }
                        )
                    } catch let refusal as LANHeldCertificate.Refusal {
                        rejection = refusal.description
                    }
                    let expected: String? =
                        switch check {
                        case .valid: nil
                        case .expired, .notYetValid: "expired or not yet valid"
                        case .renewalMargin: "1260s signed validity"
                        case .socket: "overrides --device"
                        case .timeout: "enforced timeout"
                        case .configOverride: "config override"
                        case .callerHome: "isolated cli/home"
                        }
                    if let expected {
                        #expect(rejection?.contains(expected) == true)
                    } else {
                        #expect(rejection == nil)
                    }
                }
                let actual = try Data(contentsOf: config)
                if early {
                    guard actual == original else {
                        throw AppTerminalError("Refusal changed the caller config")
                    }
                    return
                }
                let clean = try #require(
                    JSONSerialization.jsonObject(with: actual) as? [String: Any]
                )
                let expected: [String: Any] = [
                    "currentContext": "fixture",
                    "devicePins": ["fixture.local": ["principal": "fixture"]],
                    "auth": [
                        [
                            "name": "fixture",
                            "cloudGRPC": "unused.invalid:443",
                            "certificates": [held],
                        ]
                    ],
                    "analytics": ["enabled": false],
                ]
                let actualJSON = try JSONSerialization.data(
                    withJSONObject: clean,
                    options: [.sortedKeys]
                )
                let expectedJSON = try JSONSerialization.data(
                    withJSONObject: expected,
                    options: [.sortedKeys]
                )
                guard actualJSON == expectedJSON,
                    !actual.contains(Data("synthetic-private-marker".utf8))
                else { throw AppTerminalError("Held identity or sanitized fields differ") }
                let mode =
                    try FileManager.default.attributesOfItem(atPath: config.path)[.posixPermissions]
                    as? NSNumber
                #expect(mode?.intValue == 0o600)
            }
        }
    }
#endif
