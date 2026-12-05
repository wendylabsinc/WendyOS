#if os(Linux) || os(macOS)
    import Crypto
    import Foundation
    import SwiftASN1
    import Testing
    import X509

    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    @Suite("Disposable Dev private observations")
    struct DevCloudPrivateObservationControls {
        private static let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        private static let endpoint = "api.dev.wendy.sh:443"

        @Test("validates the private CLI profile and observes an installed public leaf")
        func validatesProfileAndLeaf() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                ) == nil
            )
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                ) == nil
            )

            try fixture.writeProvisioning(enrolled: true)
            let observedLeaf = try DevCloudPrivateObservation.observe(
                "leaf",
                config: fixture.config,
                source: fixture.source,
                state: fixture.state
            )
            let leaf = try #require(observedLeaf)
            #expect(leaf.principal == fixture.devicePrincipal)
            #expect(leaf.fingerprint == fixture.deviceFingerprint)
            #expect(leaf.serial == fixture.deviceSerial)

            try fixture.writeProvisioning(enrolled: false)
            #expect(
                try DevCloudPrivateObservation.observe(
                    "reset",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                ) == nil
            )
            try fixture.write("leftover", to: fixture.state.appendingPathComponent(".provisioned"))
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "reset",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                )
            }
        }

        @Test("rejects duplicate JSON members before comparing the copied profile")
        func rejectsDuplicateJSONMembers() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let text = try String(contentsOf: fixture.config, encoding: .utf8)
            let duplicate = text.replacingOccurrences(
                of: "\"enabled\":false",
                with: "\"enabled\":false,\"enabled\":false"
            )
            #expect(duplicate != text)
            try fixture.write(duplicate, to: fixture.config)
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                )
            }
        }

        @Test("refuses a redirected CLI config file")
        func refusesSymlinkedConfig() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let redirected = fixture.root.appendingPathComponent("redirected-config.json")
            try FileManager.default.createSymbolicLink(
                at: redirected,
                withDestinationURL: fixture.config
            )
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: redirected,
                    source: fixture.source,
                    state: fixture.state
                )
            }
        }

        @Test("allows learned pins only after the initial profile check")
        func separatesInitialAndFollowupPins() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            var profile = try #require(
                JSONSerialization.jsonObject(with: Data(contentsOf: fixture.config))
                    as? [String: Any]
            )
            profile["devicePins"] = [
                "fixture": [
                    "orgId": 42,
                    "principal": fixture.devicePrincipal,
                    "cloudGRPC": Self.endpoint,
                    "assetId": "11111111-2222-4333-8444-555555555555",
                    "source": "cloud",
                ]
            ]
            try fixture.write(JSONSerialization.data(withJSONObject: profile), to: fixture.config)
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                )
            }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                ) == nil
            )
        }

        @Test("refuses operator credentials retained in Agent state")
        func refusesOperatorSecretsInAgentState() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            try fixture.write(
                fixture.operatorPrivateKey,
                to: fixture.state.appendingPathComponent("unexpected.pem")
            )
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "state",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                )
            }
        }

        @Test("allows the public peer certificate in Agent state")
        func allowsPublicPeerCertificateInAgentState() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let profile = try #require(
                JSONSerialization.jsonObject(with: Data(contentsOf: fixture.config))
                    as? [String: Any]
            )
            let auth = try #require((profile["auth"] as? [[String: Any]])?.first)
            let certificates = try #require(auth["certificates"] as? [[String: Any]])
            let certificate = try #require(
                certificates.first?[
                    "pemCertificate"
                ] as? String
            )
            try fixture.write(
                certificate,
                to: fixture.state.appendingPathComponent("peer-certificate.pem")
            )

            #expect(
                try DevCloudPrivateObservation.observe(
                    "state",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                ) == nil
            )
        }

        @Test("extracts diagnostic secrets from the validated private CLI profile")
        func extractsDiagnosticSecrets() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let secrets = try DevCloudPrivateObservation.diagnosticSecrets(config: fixture.config)

            #expect(secrets.contains("synthetic-api-key-for-private-controls"))
            #expect(secrets.contains(fixture.operatorPrivateKey))
            #expect(secrets.count == 5)
        }

        private struct Fixture {
            private static let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
            private static let endpoint = "api.dev.wendy.sh:443"
            let root: URL
            let config: URL
            let source: URL
            let state: URL
            let devicePrincipal: String
            let deviceFingerprint: String
            let deviceSerial: String
            private let devicePEM: String
            let operatorPrivateKey: String

            init() throws {
                root = FileManager.default.temporaryDirectory
                    .appendingPathComponent("dev-cloud-private-observation-\(UUID().uuidString)")
                config = root.appendingPathComponent("config.json")
                source = root.appendingPathComponent("source.json")
                state = root.appendingPathComponent("agent")
                try FileManager.default.createDirectory(
                    at: state,
                    withIntermediateDirectories: true
                )

                devicePrincipal =
                    "spiffe://wendy.sh/tenant/\(Self.tenant)/device/11111111-1111-4111-8111-111111111111"
                let device = try Self.certificate(principal: devicePrincipal)
                devicePEM = device.pem
                deviceFingerprint = device.fingerprint
                deviceSerial = device.serial
                let operatorPrincipal = "spiffe://wendy.sh/tenant/\(Self.tenant)/operator/test-user"
                let operatorIdentity = try Self.certificate(principal: operatorPrincipal)
                let proofKey = operatorIdentity.privateKey
                operatorPrivateKey = proofKey
                let auth: [String: Any] = [
                    "name": "Dev test",
                    "apiKey": "synthetic-api-key-for-private-controls",
                    "oauthExpiresAt": ISO8601DateFormatter().string(
                        from: Date().addingTimeInterval(4_000)
                    ),
                    "dpopPrivateKey": proofKey,
                    "certificates": [
                        [
                            "pemCertificate": operatorIdentity.pem,
                            "pemCertificateChain": operatorIdentity.pem,
                            "pemPrivateKey": proofKey,
                            "organizationId": 42,
                            "userId": "synthetic-user",
                            "assetId": 3,
                            "principalUri": operatorPrincipal,
                        ]
                    ],
                    "cloudGRPC": Self.endpoint,
                    "cloudDashboard": "https://cloud.dev.wendy.sh",
                    "oauthIssuer": "https://auth.dev.wendy.sh/realms/konstantinsfancyorg-aafc7c12",
                    "oauthResource": "https://cloud.dev.wendy.sh/api",
                    "oauthClientId": "wendy-cli",
                    "pkiEndpoint": "https://identity.dev.pki.wendy.sh/v1/identity/certificate",
                    "pkiResource": "https://pki.wendy.sh/identity",
                ]
                let profile: [String: Any] = [
                    "auth": [auth],
                    "currentContext": "Dev test",
                    "completionPromptDismissed": true,
                    "analytics": ["enabled": false],
                    "devicePins": [String: Any](),
                ]
                let bytes = try JSONSerialization.data(withJSONObject: profile)
                try write(bytes, to: config)
                try write(bytes, to: source)
                try writeProvisioning(enrolled: false)
            }

            func writeProvisioning(enrolled: Bool) throws {
                let provisioning: [String: Any] =
                    enrolled
                    ? [
                        "enrolled": true, "cloudHost": Self.endpoint, "certPem": devicePEM,
                        "principalURI": devicePrincipal, "keyPem": NSNull(),
                    ]
                    : ["enrolled": false]
                try write(
                    JSONSerialization.data(withJSONObject: provisioning),
                    to: state.appendingPathComponent("provisioning.json")
                )
            }

            func write(_ text: String, to url: URL) throws {
                try write(Data(text.utf8), to: url)
            }

            func write(_ bytes: Data, to url: URL) throws {
                try bytes.write(to: url)
                guard chmod(url.path, 0o600) == 0 else { throw POSIXError(.EACCES) }
            }

            private static func certificate(
                principal: String
            ) throws -> (
                pem: String, privateKey: String, fingerprint: String, serial: String
            ) {
                let key = P256.Signing.PrivateKey()
                let name = try DistinguishedName { CommonName("Private observation fixture") }
                let certificate = try Certificate(
                    version: .v3,
                    serialNumber: Certificate.SerialNumber(),
                    publicKey: Certificate.PublicKey(key.publicKey),
                    notValidBefore: Date().addingTimeInterval(-60),
                    notValidAfter: Date().addingTimeInterval(4_000),
                    issuer: name,
                    subject: name,
                    signatureAlgorithm: .ecdsaWithSHA256,
                    extensions: Certificate.Extensions {
                        BasicConstraints.notCertificateAuthority
                        SubjectAlternativeNames([.uniformResourceIdentifier(principal)])
                    },
                    issuerPrivateKey: Certificate.PrivateKey(key)
                )
                let der = try certificate.serializeAsPEM().derBytes
                let fingerprint = SHA256.hash(data: Data(der)).map { String(format: "%02x", $0) }
                    .joined()
                let serialBytes = Array(certificate.serialNumber.bytes).drop(while: { $0 == 0 })
                let serial = serialBytes.map { String(format: "%02x", $0) }.joined()
                return (
                    try certificate.serializeAsPEM().pemString,
                    try Certificate.PrivateKey(key).serializeAsPEM().pemString,
                    fingerprint,
                    serial.isEmpty ? "0" : serial
                )
            }

            func cleanup() { try? FileManager.default.removeItem(at: root) }
        }
    }
#endif
