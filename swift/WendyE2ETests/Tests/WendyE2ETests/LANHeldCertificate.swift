import Foundation
import WendyE2ETesting

#if os(macOS) || os(Linux)
    #if os(Linux)
        import Glibc
    #else
        import Darwin
    #endif

    /// Reduce this scenario's isolated auth copy before the first LAN command.
    enum LANHeldCertificate {
        struct Refusal: Error, CustomStringConvertible {
            let description: String
            init(_ message: String) { description = message }
        }

        static func prepare(
            _ cli: WendyE2ESession,
            home: URL,
            override: String?,
            socket: String?,
            timeout: String?,
            now: @Sendable () -> Date = { Date() }
        ) async throws {
            guard (socket ?? "").isEmpty else {
                throw Refusal("Unset WENDY_AGENT_SOCKET before a device test; it overrides --device")
            }
            guard let timeout, !timeout.isEmpty,
                timeout.utf8.allSatisfy({ (48...57).contains($0) }),
                let seconds = Int(timeout), (1...300).contains(seconds)
            else { throw Refusal("LAN tests require an enforced timeout of 1 through 300 seconds") }

            let path = home.appendingPathComponent(".wendy/config.json").resolvingSymlinksInPath()
            let directory = path.deletingLastPathComponent()
            let sandbox = directory.deletingLastPathComponent()
            guard path.lastPathComponent == "config.json", directory.lastPathComponent == ".wendy",
                sandbox.lastPathComponent == "home",
                sandbox.deletingLastPathComponent().lastPathComponent == "cli",
                sandbox.standardizedFileURL.path
                    == home.resolvingSymlinksInPath().standardizedFileURL.path
            else { throw Refusal("LAN auth preparation requires the isolated cli/home sandbox") }
            if let override, !override.isEmpty,
                URL(fileURLWithPath: override).resolvingSymlinksInPath().standardizedFileURL.path
                    != directory.path
            {
                throw Refusal("LAN config override points outside the isolated sandbox")
            }

            typealias Object = [String: Any]
            guard
                let config = try JSONSerialization.jsonObject(with: Data(contentsOf: path))
                    as? Object,
                let entries = config["auth"] as? [Object], entries.count == 1,
                let certificates = entries[0]["certificates"] as? [Object], certificates.count == 1
            else {
                throw Refusal("LAN fixture needs exactly one auth context and one held certificate")
            }
            let held = certificates[0].filter {
                [
                    "pemCertificate", "pemCertificateChain", "pemPrivateKey",
                    "organizationId", "userId", "assetId", "principalUri",
                ].contains($0.key)
            }
            var account = entries[0].filter { ["name", "cloudGRPC"].contains($0.key) }
            account["certificates"] = [held]
            var clean = config.filter { ["currentContext", "devicePins"].contains($0.key) }
            clean["auth"] = [account]
            clean["analytics"] = ["enabled": false]

            // Create the replacement privately and atomically publish it even when the
            // subsequent validity check rejects the held certificate.
            let tmp = directory.appendingPathComponent(".lan-auth-" + UUID().uuidString)
            let fd = open(tmp.path, O_WRONLY | O_CREAT | O_EXCL | O_NOFOLLOW, 0o600)
            guard fd >= 0 else { throw Refusal("Could not stage private LAN config") }
            defer { _ = unlink(tmp.path) }
            let file = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            try file.write(contentsOf: JSONSerialization.data(withJSONObject: clean))
            try file.close()
            guard rename(tmp.path, path.path) == 0 else {
                throw Refusal("Could not replace the isolated LAN config")
            }

            guard let pem = held["pemCertificate"] as? String, !pem.isEmpty,
                let key = held["pemPrivateKey"] as? String, !key.isEmpty
            else { throw Refusal("LAN fixture requires a held certificate and private key") }
            // Only the public leaf goes to openssl. No auth JSON or key enters argv or the recording.
            let leaf = directory.appendingPathComponent(".lan-leaf-" + UUID().uuidString)
            try Data(pem.utf8).write(to: leaf, options: .withoutOverwriting)
            defer { _ = unlink(leaf.path) }
            let dates = try await cli.run(
                executable: "openssl",
                arguments: ["x509", "-in", leaf.path, "-noout", "-startdate", "-enddate"],
                timeoutSeconds: 5,
                recording: .privateCommand
            )
            guard dates.status.exitCode == 0, !dates.timedOut else {
                throw Refusal("Could not parse the held certificate")
            }
            let format = DateFormatter()
            format.locale = Locale(identifier: "en_US_POSIX")
            format.timeZone = TimeZone(secondsFromGMT: 0)
            format.dateFormat = "MMM d HH:mm:ss yyyy 'GMT'"
            let lines = dates.stdout.split(whereSeparator: \.isNewline)
            func bound(_ prefix: String) -> Date? {
                guard let line = lines.first(where: { $0.hasPrefix(prefix) }) else { return nil }
                return format.date(from: String(line.dropFirst(prefix.count)))
            }
            guard let start = bound("notBefore="), let end = bound("notAfter=") else {
                throw Refusal("Could not read the signed certificate validity dates")
            }
            let at = now()
            guard start <= at, at < end else {
                throw Refusal("Held certificate is expired or not yet valid")
            }
            guard end.timeIntervalSince(at) > Double(15 * 60 + seconds + 60) else {
                throw Refusal(
                    "LAN fixture needs more than \(15 * 60 + seconds + 60)s signed validity remaining (15min renewal margin + \(seconds)s test bound + 60s shutdown). Use a sufficiently long-lived held certificate."
                )
            }
        }
    }
#endif
