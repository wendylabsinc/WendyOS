#if os(Linux) || os(macOS)
    import CoreFoundation
    import Crypto
    import Foundation
    import SwiftASN1
    import X509
    import WendyE2ETesting

    #if canImport(CDispatch)
        import CDispatch
    #endif

    #if os(Linux)
        import Glibc
    #elseif os(macOS)
        import Darwin
    #endif

    /// Private profile and Agent-state checks for the disposable Dev journey.
    enum DevCloudPrivateObservation {
        struct Leaf: Codable, Equatable, Sendable {
            let principal, fingerprint, serial: String
        }

        enum Failure: Error {
            case invalidProfile, invalidLeaf, invalidAgentState, unsafeFile
        }

        private static let tenant = "45daaa8d-c04a-44b7-929e-b70aa6c124b9"
        private static let endpoint = "api.dev.wendy.sh:443"
        private static let initialWindow: TimeInterval = 35 * 60
        private static let followupWindow: TimeInterval = max(15 * 60, 90) + 120 + 5
        private static let enrollmentKeys = [
            "device-key.pem", "device-key.pem.next", "acme-account-key.pem",
            "acme-account-key.pem.d",
            "acme-enrollment.json", "device-encryption-key.json", "device.pem", "ca.pem",
            ".provisioned",
        ]
        private static let routes = [
            "cloudGRPC": endpoint,
            "cloudDashboard": "https://cloud.dev.wendy.sh",
            "oauthIssuer": "https://auth.dev.wendy.sh/realms/konstantinsfancyorg-aafc7c12",
            "oauthResource": "https://cloud.dev.wendy.sh/api",
            "oauthClientId": "wendy-cli",
            "pkiEndpoint": "https://identity.dev.pki.wendy.sh/v1/identity/certificate",
            "pkiResource": "https://pki.wendy.sh/identity",
        ]

        private static let authFields = Set(routes.keys).union([
            "name", "apiKey", "oauthExpiresAt", "dpopPrivateKey", "certificates",
        ])
        private static let certificateFields: Set<String> = [
            "pemCertificate", "pemCertificateChain", "pemPrivateKey", "organizationId", "userId",
            "assetId",
            "principalUri",
        ]

        #if os(Linux)
            private static let fileTypeMask = mode_t(Glibc.S_IFMT)
        #else
            private static let fileTypeMask = mode_t(Darwin.S_IFMT)
        #endif

        static func observe(
            _ phase: String,
            config: URL,
            source: URL,
            state: URL,
            now: Date = .now
        ) throws -> Leaf? {
            guard ["initial", "profile", "leaf", "reset", "state"].contains(phase) else {
                throw Failure.invalidProfile
            }
            let initial = phase == "initial"
            let sourceProfile = try cliConfig(source, initial: initial, now: now)
            let currentProfile = try cliConfig(config, initial: initial, now: now)
            guard
                try canonicalJSON(sourceProfile.auth) == canonicalJSON(currentProfile.auth),
                sourceProfile.context == currentProfile.context
            else { throw Failure.invalidProfile }

            if phase == "leaf" {
                return try installedLeaf(state)
            }
            if phase == "reset" || phase == "state" {
                try noOperatorSecrets(state, auth: currentProfile.auth)
            }
            if phase == "reset" {
                for name in enrollmentKeys {
                    try requireAbsent(state.appendingPathComponent(name))
                }
                let persisted = try jsonObject(
                    readRegular(state.appendingPathComponent("provisioning.json"), limit: nil)
                )
                guard boolean(persisted["enrolled"]) == false,
                    ![
                        "certPem", "chainPem", "keyPem", "principalURI", "acmeDirectoryURL",
                        "cloudHost",
                    ]
                    .contains(where: { truthy(persisted[$0]) })
                else { throw Failure.invalidAgentState }
            }
            return nil
        }

        /// Values that must never appear in persisted CLI failure diagnostics.
        static func diagnosticSecrets(config: URL) throws -> [String] {
            let auth = try cliConfig(config, initial: false).auth
            guard let apiKey = auth["apiKey"] as? String,
                let dpopPrivateKey = auth["dpopPrivateKey"] as? String,
                let certificates = auth["certificates"] as? [[String: Any]],
                certificates.count == 1,
                let certificate = certificates.first,
                let pemPrivateKey = certificate["pemPrivateKey"] as? String,
                let pemCertificate = certificate["pemCertificate"] as? String,
                let pemCertificateChain = certificate["pemCertificateChain"] as? String
            else { throw Failure.invalidProfile }
            return [apiKey, dpopPrivateKey, pemPrivateKey, pemCertificate, pemCertificateChain]
        }

        private struct Profile {
            let auth: [String: Any]
            let context: String
        }

        private static func cliConfig(
            _ url: URL,
            initial: Bool,
            now: Date = .now
        ) throws -> Profile {
            let document = try jsonObject(readPrivateConfig(url))
            guard
                Set(document.keys) == [
                    "auth", "currentContext", "completionPromptDismissed", "analytics",
                    "devicePins",
                ],
                boolean(document["completionPromptDismissed"]) == true,
                let analytics = document["analytics"] as? [String: Any],
                Set(analytics.keys) == ["enabled"],
                boolean(analytics["enabled"]) == false,
                let pins = document["devicePins"] as? [String: Any],
                let auth = document["auth"] as? [[String: Any]], auth.count == 1,
                let context = document["currentContext"] as? String
            else { throw Failure.invalidProfile }
            try noRefreshOrReferences(document)

            let entry = auth[0]
            guard Set(entry.keys).isSubset(of: authFields),
                authFields.isSubset(of: Set(entry.keys)),
                entry.allSatisfy({ key, value in key == "certificates" || nonemptyString(value) }),
                routes.allSatisfy({ entry[$0.key] as? String == $0.value }),
                entry["name"] as? String == context,
                let certificateRows = entry["certificates"] as? [[String: Any]],
                certificateRows.count == 1
            else { throw Failure.invalidProfile }
            let certificateEntry = certificateRows[0]
            guard Set(certificateEntry.keys).isSubset(of: certificateFields),
                [
                    "pemCertificate", "pemCertificateChain", "pemPrivateKey", "organizationId",
                    "principalUri",
                ]
                .allSatisfy({ certificateEntry[$0] != nil }),
                certificateEntry.allSatisfy({ key, value in
                    if key == "organizationId" || key == "assetId" {
                        return nonnegativeInteger(value) != nil
                    }
                    return nonemptyString(value)
                }),
                let operatorPrincipal = certificateEntry["principalUri"] as? String,
                principal(operatorPrincipal, kind: "operator") != nil,
                let pem = certificateEntry["pemCertificate"] as? String,
                let chain = certificateEntry["pemCertificateChain"] as? String,
                let certificateKey = certificateEntry["pemPrivateKey"] as? String,
                let proofKey = entry["dpopPrivateKey"] as? String,
                proofKey.hasPrefix("-----BEGIN "), proofKey.contains("PRIVATE KEY-----"),
                certificateKey == proofKey
            else { throw Failure.invalidProfile }

            let leaf = try certificate(pem)
            guard leaf.principal == operatorPrincipal,
                let accessExpiry = date(entry["oauthExpiresAt"] as? String),
                accessExpiry.timeIntervalSince(now) > (initial ? initialWindow : followupWindow),
                leaf.notAfter.timeIntervalSince(now) > (initial ? initialWindow : followupWindow),
                let organizationID = nonnegativeInteger(certificateEntry["organizationId"])
            else { throw Failure.invalidProfile }
            _ = chain

            if initial, !pins.isEmpty { throw Failure.invalidProfile }
            for value in pins.values {
                guard let pin = value as? [String: Any],
                    Set(["orgId", "principal", "cloudGRPC", "assetId"]).isSubset(of: Set(pin.keys)),
                    Set(pin.keys).isSubset(
                        of: Set(["orgId", "principal", "cloudGRPC", "assetId", "source"])
                    ),
                    nonnegativeInteger(pin["orgId"]) == organizationID,
                    pin["cloudGRPC"] as? String == endpoint,
                    let assetID = pin["assetId"] as? String, validID(assetID),
                    let devicePrincipal = pin["principal"] as? String,
                    principal(devicePrincipal, kind: "device") != nil,
                    pin["source"] == nil
                        || ["cloud", "lan", "mdns"].contains(pin["source"] as? String ?? "")
                else { throw Failure.invalidProfile }
            }
            return Profile(auth: entry, context: context)
        }

        private static func installedLeaf(_ state: URL) throws -> Leaf {
            let persisted = try jsonObject(
                readRegular(state.appendingPathComponent("provisioning.json"), limit: nil)
            )
            guard boolean(persisted["enrolled"]) == true,
                persisted["cloudHost"] as? String == endpoint,
                !truthy(persisted["keyPem"]),
                let pem = persisted["certPem"] as? String,
                let expected = persisted["principalURI"] as? String
            else { throw Failure.invalidLeaf }
            let facts = try certificate(pem)
            guard facts.principal == expected, principal(facts.principal, kind: "device") != nil
            else {
                throw Failure.invalidLeaf
            }
            return Leaf(
                principal: facts.principal,
                fingerprint: facts.fingerprint,
                serial: facts.serial
            )
        }

        private struct CertificateFacts {
            let principal, fingerprint, serial: String
            let notAfter: Date
        }

        private static func certificate(_ pem: String) throws -> CertificateFacts {
            let der = try PEMDocument(pemString: pem).derBytes
            let certificate = try Certificate(derEncoded: DER.parse(der), withIdentifier: .sequence)
            guard let names = try certificate.extensions.subjectAlternativeNames else {
                throw Failure.invalidProfile
            }
            let uris = names.compactMap { name -> String? in
                guard case .uniformResourceIdentifier(let uri) = name else { return nil }
                return uri
            }
            guard uris.count == 1 else { throw Failure.invalidProfile }
            var serialBytes = Array(certificate.serialNumber.bytes)
            while serialBytes.first == 0 { serialBytes.removeFirst() }
            let serial = serialBytes.map { String(format: "%02x", $0) }.joined()
            let fingerprint = SHA256.hash(data: Data(der)).map { String(format: "%02x", $0) }
                .joined()
            return CertificateFacts(
                principal: uris[0],
                fingerprint: fingerprint,
                serial: serial.isEmpty ? "0" : serial,
                notAfter: certificate.notValidAfter
            )
        }

        private static func noOperatorSecrets(_ root: URL, auth: [String: Any]) throws {
            guard let apiKey = auth["apiKey"] as? String,
                let proofKey = auth["dpopPrivateKey"] as? String,
                let certificates = auth["certificates"] as? [[String: Any]],
                certificates.count == 1,
                let certificateKey = certificates[0]["pemPrivateKey"] as? String
            else { throw Failure.invalidProfile }
            let secrets = [apiKey, proofKey, certificateKey].map { Data($0.utf8) }
            var pending = [root]
            while let directory = pending.popLast() {
                let children = try FileManager.default.contentsOfDirectory(
                    at: directory,
                    includingPropertiesForKeys: nil
                )
                for child in children {
                    var info = stat()
                    guard lstat(child.path, &info) == 0 else { throw Failure.unsafeFile }
                    let kind = info.st_mode & fileTypeMask
                    #if os(Linux)
                        let symbolicLink = mode_t(Glibc.S_IFLNK)
                        let directory = mode_t(Glibc.S_IFDIR)
                        let regularFile = mode_t(Glibc.S_IFREG)
                    #else
                        let symbolicLink = mode_t(Darwin.S_IFLNK)
                        let directory = mode_t(Darwin.S_IFDIR)
                        let regularFile = mode_t(Darwin.S_IFREG)
                    #endif
                    if kind == symbolicLink { throw Failure.unsafeFile }
                    if kind == directory {
                        pending.append(child)
                    } else if kind == regularFile {
                        let bytes = try readRegular(child, limit: nil)
                        guard
                            !secrets.contains(where: { !$0.isEmpty && bytes.range(of: $0) != nil })
                        else {
                            throw Failure.invalidAgentState
                        }
                    }
                }
            }
        }

        private static func noRefreshOrReferences(_ value: Any) throws {
            if let object = value as? [String: Any] {
                for (key, child) in object {
                    let normalized = key.lowercased()
                    guard !normalized.contains("refresh"), !normalized.contains("registry") else {
                        throw Failure.invalidProfile
                    }
                    try noRefreshOrReferences(child)
                }
            } else if let values = value as? [Any] {
                for child in values { try noRefreshOrReferences(child) }
            } else if let string = value as? String {
                let normalized = string.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                guard
                    !["keychain:", "secret:", "secret-store:", "file:"].contains(
                        where: normalized.hasPrefix
                    )
                else {
                    throw Failure.invalidProfile
                }
            }
        }

        private static func readPrivateConfig(_ url: URL) throws -> Data {
            var before = stat()
            guard lstat(url.path, &before) == 0,
                before.st_mode & fileTypeMask == mode_t(S_IFREG),
                before.st_uid == getuid(), before.st_nlink == 1, before.st_mode & 0o7777 == 0o600
            else { throw Failure.unsafeFile }
            let bytes = try readRegular(
                url,
                limit: 1_048_576,
                expectedIdentity: (before.st_dev, before.st_ino)
            )
            var after = stat()
            guard lstat(url.path, &after) == 0, after.st_dev == before.st_dev,
                after.st_ino == before.st_ino,
                after.st_mode & 0o7777 == 0o600
            else { throw Failure.unsafeFile }
            return bytes
        }

        private static func readRegular(
            _ url: URL,
            limit: Int?,
            expectedIdentity: (device: dev_t, inode: ino_t)? = nil
        ) throws -> Data {
            let descriptor = open(url.path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK)
            guard descriptor >= 0 else { throw Failure.unsafeFile }
            defer { _ = close(descriptor) }
            var before = stat()
            guard fstat(descriptor, &before) == 0,
                before.st_mode & fileTypeMask == mode_t(S_IFREG),
                expectedIdentity == nil
                    || (before.st_dev == expectedIdentity?.device
                        && before.st_ino == expectedIdentity?.inode),
                limit == nil || (before.st_size >= 0 && before.st_size <= limit!)
            else { throw Failure.unsafeFile }
            let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: false)
            var data = Data()
            while let chunk = try handle.read(upToCount: 65_536), !chunk.isEmpty {
                guard limit == nil || data.count <= limit! - chunk.count else {
                    throw Failure.unsafeFile
                }
                data.append(chunk)
            }
            var after = stat()
            guard fstat(descriptor, &after) == 0, before.st_dev == after.st_dev,
                before.st_ino == after.st_ino,
                after.st_size == data.count
            else { throw Failure.unsafeFile }
            return data
        }

        private static func jsonObject(_ data: Data) throws -> [String: Any] {
            try WendyFixtureJSON.object(data, requireUniqueKeys: true)
        }

        private static func canonicalJSON(_ value: Any) throws -> Data {
            try JSONSerialization.data(
                withJSONObject: value,
                options: [.sortedKeys, .withoutEscapingSlashes]
            )
        }

        private static func principal(_ value: String, kind: String) -> String? {
            let fields = value.components(separatedBy: "/")
            guard fields.count == 7, fields[0] == "spiffe:", fields[1].isEmpty,
                fields[2] == "wendy.sh", fields[3] == "tenant", fields[4] == tenant,
                fields[5] == kind, !fields[6].isEmpty, fields[6] != ".", fields[6] != "..",
                !["%", ",", "\\"].contains(where: fields[6].contains),
                value == "spiffe://wendy.sh/tenant/\(tenant)/\(kind)/\(fields[6])"
            else { return nil }
            if kind == "device", !validID(fields[6]) { return nil }
            return fields[6]
        }

        private static func validID(_ value: String) -> Bool {
            UUID(uuidString: value)?.uuidString.lowercased() == value
                && value != "00000000-0000-0000-0000-000000000000"
        }

        private static func nonemptyString(_ value: Any) -> Bool {
            guard let string = value as? String else { return false }
            return !string.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }

        private static func nonnegativeInteger(_ value: Any?) -> Int64? {
            guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID(),
                number.doubleValue.isFinite, number.doubleValue >= 0,
                number.doubleValue.rounded() == number.doubleValue,
                number.doubleValue <= Double(Int64.max)
            else { return nil }
            return number.int64Value
        }

        private static func boolean(_ value: Any?) -> Bool? {
            guard let number = value as? NSNumber, CFGetTypeID(number) == CFBooleanGetTypeID()
            else { return nil }
            return number.boolValue
        }

        private static func truthy(_ value: Any?) -> Bool {
            guard let value, !(value is NSNull) else { return false }
            if let string = value as? String { return !string.isEmpty }
            if let number = value as? NSNumber { return number.doubleValue != 0 }
            if let array = value as? [Any] { return !array.isEmpty }
            if let object = value as? [String: Any] { return !object.isEmpty }
            return true
        }

        private static func date(_ value: String?) -> Date? {
            guard let value else { return nil }
            let fractional = ISO8601DateFormatter()
            fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            if let parsed = fractional.date(from: value) { return parsed }
            let whole = ISO8601DateFormatter()
            whole.formatOptions = [.withInternetDateTime]
            return whole.date(from: value)
        }

        private static func requireAbsent(_ url: URL) throws {
            var info = stat()
            if lstat(url.path, &info) == 0 { throw Failure.invalidAgentState }
            guard errno == ENOENT else { throw Failure.unsafeFile }
        }
    }
#endif
