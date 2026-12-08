#if os(Linux) || os(macOS)
    import Foundation
    import Testing

    @Suite("Dev CLI diagnostic privacy controls")
    struct DevCloudCLIDiagnosticsControls {
        @Test("retains separate ordinary streams and their original byte counts")
        func retainsOrdinaryFailure() {
            let record = DevCloudCLIDiagnostics.record(
                command: ["device", "unenroll", "--check"],
                exit: 9,
                stdout: "partial output\n",
                stderr: "reset resource cleanup incomplete\n",
                secrets: ["synthetic-private-value"]
            )

            #expect(record.exit == 9)
            #expect(record.stdout == "partial output\n")
            #expect(record.stderr == "reset resource cleanup incomplete\n")
            #expect(record.stdoutBytes == 15)
            #expect(record.stderrBytes == 34)
            #expect(record.withheldForPrivacy == false)
            #expect(record.stdoutTruncated == false)
            #expect(record.stderrTruncated == false)
        }

        @Test("withholds full, escaped and cross-stream credential values")
        func withholdsCredentialValues() {
            let secret = "private \"credential\" ☃ " + String(repeating: "x", count: 40)
            let escaped = #"private \"credential\" \u2603 "# + String(repeating: "x", count: 40)
            let longLine = String(repeating: "credential-line-", count: 4)
            for (stdout, stderr, values) in [
                ("", secret, [secret]),
                (String(secret.prefix(12)), String(secret.dropFirst(12)), [secret]),
                ("", "prefix " + escaped, [secret]),
                ("", "prefix " + longLine + " suffix", ["start\n" + longLine + "\nend"]),
            ] {
                let record = DevCloudCLIDiagnostics.record(
                    command: ["auth", "status"],
                    exit: 1,
                    stdout: stdout,
                    stderr: stderr,
                    secrets: values
                )
                #expect(record.withheldForPrivacy)
                #expect(record.stdout == nil)
                #expect(record.stderr == nil)
                #expect(record.stdoutTruncated == nil)
                #expect(record.stderrTruncated == nil)
            }
        }

        @Test("withholds PEM and compact token patterns without configured values")
        func withholdsCredentialPatterns() {
            for output in [
                "-----BEGIN EC PRIVATE KEY-----\nfixture\n-----END EC PRIVATE KEY-----",
                "-----BEGIN CERTIFICATE-----\nfixture\n-----END CERTIFICATE-----",
                "grant eyJabcdefghijk.abcdefghijk.abcdefghijk was rejected",
            ] {
                let record = DevCloudCLIDiagnostics.record(
                    command: ["cloud", "discover"],
                    exit: 1,
                    stdout: "",
                    stderr: output,
                    secrets: []
                )
                #expect(record.withheldForPrivacy)
                #expect(record.stderr == nil)
            }
        }

        @Test("scans beyond the retained prefix and truncates on a UTF-8 boundary")
        func scansTailAndBoundsUTF8() {
            let secret = "tail-secret-" + String(repeating: "q", count: 30)
            let withTail = DevCloudCLIDiagnostics.record(
                command: ["cloud", "discover"],
                exit: 2,
                stdout: "",
                stderr: String(repeating: "x", count: 20_000) + secret,
                secrets: [secret]
            )
            #expect(withTail.withheldForPrivacy)

            let bounded = DevCloudCLIDiagnostics.record(
                command: ["cloud", "discover"],
                exit: 2,
                stdout: String(repeating: "x", count: 8_191) + "é",
                stderr: "ordinary failure",
                secrets: []
            )
            #expect(bounded.stdout?.utf8.count == 8_191)
            #expect(bounded.stdoutTruncated == true)
            #expect(bounded.stderrTruncated == false)
        }

        @Test("writes a private atomic record without withheld stream fields")
        func writesPrivateRecord() throws {
            let root = FileManager.default.temporaryDirectory
                .appendingPathComponent("dev-cloud-diagnostics-\(UUID().uuidString)")
            try FileManager.default.createDirectory(
                at: root,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            defer { try? FileManager.default.removeItem(at: root) }
            let destination = root.appendingPathComponent("dev-cloud-cli-diagnostics.json")
            let secret = "synthetic API key that must never be written"
            let record = DevCloudCLIDiagnostics.record(
                command: ["cloud", "discover"],
                exit: 1,
                stdout: "",
                stderr: "rejected " + secret,
                secrets: [secret]
            )
            try DevCloudCLIDiagnostics.write([record], to: destination)

            let data = try Data(contentsOf: destination)
            let object = try #require(
                JSONSerialization.jsonObject(with: data) as? [[String: Any]]
            )
            let row = try #require(object.first)
            #expect(row["withheldForPrivacy"] as? Bool == true)
            #expect(row["stderr"] == nil)
            #expect(row["stdout"] == nil)
            #expect(!String(decoding: data, as: UTF8.self).contains(secret))
            let attributes = try FileManager.default.attributesOfItem(atPath: destination.path)
            #expect((attributes[.posixPermissions] as? NSNumber)?.intValue == 0o600)
        }
    }
#endif
