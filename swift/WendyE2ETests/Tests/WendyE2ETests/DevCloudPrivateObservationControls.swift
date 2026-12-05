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

        @Test("rejects refresh, registry, and secret-reference authority")
        func rejectsRefreshRegistryAndSecretReferences() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let baseline = try profile(fixture)
            for (field, value) in [
                ("refreshToken", "synthetic-refresh" as Any),
                ("oauthRefreshTokenRef", "synthetic-refresh-ref" as Any),
                ("registryPrivateKey", "synthetic-registry-key" as Any),
                ("registryKeyId", "synthetic-registry-id" as Any),
                ("apiKey", "keychain:synthetic" as Any),
                ("dpopPrivateKey", "secret-store:synthetic" as Any),
            ] {
                let invalid = try mutatingAuth(in: baseline) { $0[field] = value }
                try expectRejected(invalid, fixture: fixture)
            }
        }

        @Test("rejects typed nested fields and unexpected profile settings")
        func rejectsTypedNestedAndUnexpectedValues() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let baseline = try profile(fixture)
            let invalid = [
                try mutatingAuth(in: baseline) { $0["apiKey"] = ["nested": "value"] },
                try mutatingCertificate(in: baseline) { $0["userId"] = ["nested": "value"] },
                try mutatingCertificate(in: baseline) {
                    $0["organizationId"] = NSNumber(value: true)
                },
                try mutating(in: baseline) { $0["analytics"] = ["enabled": NSNumber(value: 0)] },
                try mutatingAuth(in: baseline) { $0["unexpected"] = "value" },
            ]
            for profile in invalid { try expectRejected(profile, fixture: fixture) }
        }

        @Test("rejects a wrong operator tenant or route")
        func rejectsWrongOperatorTenantOrRoute() throws {
            let fixture = try Fixture()
            defer { fixture.cleanup() }
            let baseline = try profile(fixture)
            let wrongTenant = try mutatingCertificate(in: baseline) {
                $0["principalUri"] = "spiffe://wendy.sh/tenant/other/operator/test-user"
            }
            let wrongRoute = try mutatingAuth(in: baseline) {
                $0["cloudGRPC"] = "api.wendy.dev:443"
            }
            try expectRejected(wrongTenant, fixture: fixture)
            try expectRejected(wrongRoute, fixture: fixture)

            let mismatchedCertificate = try Fixture(
                operatorCertificatePrincipal:
                    "spiffe://wendy.sh/tenant/\(Self.tenant)/operator/other-user"
            )
            defer { mismatchedCertificate.cleanup() }
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: mismatchedCertificate.config,
                    source: mismatchedCertificate.source,
                    state: mismatchedCertificate.state
                )
            }
        }

        @Test("enforces separate initial and follow-up credential windows")
        func enforcesCredentialWindows() throws {
            let shortInitialAccess = try Fixture()
            defer { shortInitialAccess.cleanup() }
            var initialProfile = try profile(shortInitialAccess)
            var initialAuth = try #require(initialProfile["auth"] as? [[String: Any]])
            initialAuth[0]["oauthExpiresAt"] = ISO8601DateFormatter().string(
                from: Date().addingTimeInterval(34 * 60)
            )
            initialProfile["auth"] = initialAuth
            let initialBytes = try JSONSerialization.data(withJSONObject: initialProfile)
            try shortInitialAccess.write(initialBytes, to: shortInitialAccess.config)
            try shortInitialAccess.write(initialBytes, to: shortInitialAccess.source)
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: shortInitialAccess.config,
                    source: shortInitialAccess.source,
                    state: shortInitialAccess.state
                )
            }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: shortInitialAccess.config,
                    source: shortInitialAccess.source,
                    state: shortInitialAccess.state
                ) == nil
            )

            let shortInitialCertificate = try Fixture(operatorCertificateLifetime: 34 * 60)
            defer { shortInitialCertificate.cleanup() }
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: shortInitialCertificate.config,
                    source: shortInitialCertificate.source,
                    state: shortInitialCertificate.state
                )
            }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: shortInitialCertificate.config,
                    source: shortInitialCertificate.source,
                    state: shortInitialCertificate.state
                ) == nil
            )

            let shortFollowupCertificate = try Fixture(operatorCertificateLifetime: 1_024)
            defer { shortFollowupCertificate.cleanup() }
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: shortFollowupCertificate.config,
                    source: shortFollowupCertificate.source,
                    state: shortFollowupCertificate.state
                )
            }
            let sufficientFollowupCertificate = try Fixture(operatorCertificateLifetime: 1_100)
            defer { sufficientFollowupCertificate.cleanup() }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: sufficientFollowupCertificate.config,
                    source: sufficientFollowupCertificate.source,
                    state: sufficientFollowupCertificate.state
                ) == nil
            )

            let followup = try Fixture()
            defer { followup.cleanup() }
            let baseline = try profile(followup)
            let shortAccess = try mutatingAuth(in: baseline) {
                $0["oauthExpiresAt"] = ISO8601DateFormatter().string(
                    from: Date().addingTimeInterval(1_024)
                )
            }
            try expectRejected(shortAccess, fixture: followup, phase: "profile")
            let sufficientAccess = try mutatingAuth(in: baseline) {
                $0["oauthExpiresAt"] = ISO8601DateFormatter().string(
                    from: Date().addingTimeInterval(1_100)
                )
            }
            let sufficientAccessBytes = try JSONSerialization.data(withJSONObject: sufficientAccess)
            try followup.write(sufficientAccessBytes, to: followup.config)
            try followup.write(sufficientAccessBytes, to: followup.source)
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: followup.config,
                    source: followup.source,
                    state: followup.state
                ) == nil
            )
        }

        @Test("uses the follow-up window after the initial enrollment check")
        func usesFollowupWindowAfterInitialCheck() throws {
            let reference = Date(timeIntervalSince1970: floor(Date().timeIntervalSince1970))
            let fixture = try Fixture(
                operatorCertificateLifetime: 2_160,
                oauthAccessLifetime: 2_160,
                referenceDate: reference
            )
            defer { fixture.cleanup() }

            #expect(
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state,
                    now: reference
                ) == nil
            )
            let atInitialThreshold = reference.addingTimeInterval(60)
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state,
                    now: atInitialThreshold
                )
            }
            let afterInitialCommand = reference.addingTimeInterval(61)
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state,
                    now: afterInitialCommand
                ) == nil
            )
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "initial",
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state,
                    now: afterInitialCommand
                )
            }

            let exactFollowupMargin = try Fixture(
                operatorCertificateLifetime: 1_025,
                oauthAccessLifetime: 1_025,
                referenceDate: reference
            )
            defer { exactFollowupMargin.cleanup() }
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: exactFollowupMargin.config,
                    source: exactFollowupMargin.source,
                    state: exactFollowupMargin.state,
                    now: reference
                )
            }

            let beyondFollowupMargin = try Fixture(
                operatorCertificateLifetime: 1_026,
                oauthAccessLifetime: 1_026,
                referenceDate: reference
            )
            defer { beyondFollowupMargin.cleanup() }
            #expect(
                try DevCloudPrivateObservation.observe(
                    "profile",
                    config: beyondFollowupMargin.config,
                    source: beyondFollowupMargin.source,
                    state: beyondFollowupMargin.state,
                    now: reference
                ) == nil
            )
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

        private func profile(_ fixture: Fixture) throws -> [String: Any] {
            try #require(
                JSONSerialization.jsonObject(with: Data(contentsOf: fixture.source))
                    as? [String: Any]
            )
        }

        private func mutating(
            in profile: [String: Any],
            _ update: (inout [String: Any]) throws -> Void
        ) throws -> [String: Any] {
            var result = profile
            try update(&result)
            return result
        }

        private func mutatingAuth(
            in profile: [String: Any],
            _ update: (inout [String: Any]) throws -> Void
        ) throws -> [String: Any] {
            try mutating(in: profile) { result in
                var rows = try #require(result["auth"] as? [[String: Any]])
                var auth = try #require(rows.first)
                try update(&auth)
                rows[0] = auth
                result["auth"] = rows
            }
        }

        private func mutatingCertificate(
            in profile: [String: Any],
            _ update: (inout [String: Any]) throws -> Void
        ) throws -> [String: Any] {
            try mutatingAuth(in: profile) { auth in
                var rows = try #require(auth["certificates"] as? [[String: Any]])
                var certificate = try #require(rows.first)
                try update(&certificate)
                rows[0] = certificate
                auth["certificates"] = rows
            }
        }

        private func expectRejected(
            _ profile: [String: Any],
            fixture: Fixture,
            phase: String = "initial"
        ) throws {
            try fixture.write(JSONSerialization.data(withJSONObject: profile), to: fixture.config)
            #expect(throws: (any Error).self) {
                try DevCloudPrivateObservation.observe(
                    phase,
                    config: fixture.config,
                    source: fixture.source,
                    state: fixture.state
                )
            }
            try fixture.write(Data(contentsOf: fixture.source), to: fixture.config)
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

            init(
                operatorCertificateLifetime: TimeInterval = 4_000,
                operatorCertificatePrincipal: String? = nil,
                oauthAccessLifetime: TimeInterval = 4_000,
                referenceDate: Date = .now
            ) throws {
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
                let device = try Self.certificate(
                    principal: devicePrincipal,
                    referenceDate: referenceDate
                )
                devicePEM = device.pem
                deviceFingerprint = device.fingerprint
                deviceSerial = device.serial
                let operatorPrincipal = "spiffe://wendy.sh/tenant/\(Self.tenant)/operator/test-user"
                let operatorIdentity = try Self.certificate(
                    principal: operatorCertificatePrincipal ?? operatorPrincipal,
                    lifetime: operatorCertificateLifetime,
                    referenceDate: referenceDate
                )
                let proofKey = operatorIdentity.privateKey
                operatorPrivateKey = proofKey
                let auth: [String: Any] = [
                    "name": "Dev test",
                    "apiKey": "synthetic-api-key-for-private-controls",
                    "oauthExpiresAt": ISO8601DateFormatter().string(
                        from: referenceDate.addingTimeInterval(oauthAccessLifetime)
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
                principal: String,
                lifetime: TimeInterval = 4_000,
                referenceDate: Date = .now
            ) throws -> (
                pem: String, privateKey: String, fingerprint: String, serial: String
            ) {
                let key = P256.Signing.PrivateKey()
                let name = try DistinguishedName { CommonName("Private observation fixture") }
                let certificate = try Certificate(
                    version: .v3,
                    serialNumber: Certificate.SerialNumber(),
                    publicKey: Certificate.PublicKey(key.publicKey),
                    notValidBefore: referenceDate.addingTimeInterval(-60),
                    notValidAfter: referenceDate.addingTimeInterval(lifetime),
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
