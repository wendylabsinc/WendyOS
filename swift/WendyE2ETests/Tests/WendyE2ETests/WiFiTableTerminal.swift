#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    enum WiFiTableTerminal {
        enum PrivacyError: Error { case invalidFixturePassphrase, inputEchoed, unsafeInputMode }

        /// Wi-Fi writes the passphrase to the PTY only after the CLI disables echo.
        static func enterPassphrase(_ bytes: [UInt8], into terminal: DashboardTerminal) async throws
        {
            let attributes = try await terminal.child.terminalAttributes()
            guard !attributes.isCanonical && !attributes.echoesInput else {
                throw PrivacyError.unsafeInputMode
            }
            try await terminal.child.write(bytes, deadline: .now.advanced(by: .seconds(2)))
        }

        static func run(
            in cli: WendyE2ESession,
            executable: String,
            arguments: [String],
            passphrase: [UInt8],
            body: @Sendable (DashboardTerminal) async throws -> Void
        ) async throws {
            guard passphrase.count == 40,
                passphrase.allSatisfy({ (48...57).contains($0) || (97...102).contains($0) })
            else { throw PrivacyError.invalidFixturePassphrase }
            try await cli.withProcess(
                executable: executable,
                arguments: arguments,
                mode: .pty(rows: 24, columns: 120),
                timeoutSeconds: 120,
                recording: .privateCommand
            ) { child in
                let terminal = try DashboardTerminal(
                    child,
                    rows: 24,
                    columns: 120,
                    forbidden: [String(decoding: passphrase, as: UTF8.self)],
                    check: { _ in }
                )
                do {
                    try await body(terminal)
                    try await terminal.quit()
                } catch {
                    // Drain any last bytes before checking for an echo. Never persist PTY output.
                    do { try await child.cleanup() } catch {
                        Issue.record(error, "Wi-Fi terminal cleanup failed")
                    }
                    if Data(try await child.stdoutSnapshot()).range(of: Data(passphrase)) != nil {
                        throw PrivacyError.inputEchoed
                    }
                    throw error
                }
                if Data(try await child.stdoutSnapshot()).range(of: Data(passphrase)) != nil {
                    throw PrivacyError.inputEchoed
                }
            }
        }
    }
#endif
