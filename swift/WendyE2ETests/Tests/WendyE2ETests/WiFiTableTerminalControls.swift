#if os(Linux) || os(macOS)
    import Foundation
    import Testing
    import WendyE2ETesting

    struct WiFiTableTerminalControls {
        private func checkArtifacts(_ recorder: WendyE2ERecorder, secret: [UInt8]) throws {
            let record = try String(contentsOfFile: recorder.recordPath, encoding: .utf8)
            let redacted =
                record.contains("<private>") && !record.contains("private-wifi-prompt")
            #expect(redacted)
            let files = FileManager.default
            let root = URL(fileURLWithPath: recorder.testDirectoryPath)
            let entries = try #require(
                files.enumerator(at: root, includingPropertiesForKeys: [.isRegularFileKey])
            )
            for case let file as URL in entries {
                guard
                    try file.resourceValues(forKeys: [.isRegularFileKey]).isRegularFile
                        == true
                else { continue }
                #expect(file.pathExtension != "pty")
                let contents = try Data(contentsOf: file)
                let privateBytesAbsent =
                    contents.range(of: Data(secret)) == nil
                    && contents.range(of: Data("private-wifi-prompt".utf8)) == nil
                #expect(privateBytesAbsent)
            }
        }

        @Test func discardsPrivateOutputOnQuitAndEchoFailure() async throws {
            let recorder = try WendyE2ERecorder(
                filePath: #filePath,
                function: #function,
                line: #line
            )
            let session = try await WendyE2ESession.begin(for: .current, recorder: recorder)
            let script = #"""
                initial=$(stty -g) || exit 2
                stty raw -echo || exit 2
                printf 'private-wifi-prompt'
                value=$(dd bs=1 count=40 2>/dev/null)
                if [ "$1" = echo ]; then printf '%s' "$value"; fi
                printf '\r\nmasked'
                key=$(dd bs=1 count=1 2>/dev/null)
                if [ "$1" = late-echo ]; then printf '%s' "$value"; fi
                stty "$initial" || exit 2
                test "$key" = q
                """#
            do {
                for mode in ["success", "echo", "late-echo"] {
                    let token =
                        UUID().uuidString.lowercased().replacingOccurrences(of: "-", with: "")
                        + "abcdabcd"
                    let secret = Array(token.utf8)
                    var echoRejected = false
                    do {
                        try await WiFiTableTerminal.run(
                            in: session,
                            executable: "/bin/sh",
                            arguments: ["-c", script, "control", mode],
                            passphrase: secret
                        ) { terminal in
                            try await terminal.waitFor("password prompt") {
                                $0[0].contains("private-wifi-prompt")
                            }
                            try await WiFiTableTerminal.enterPassphrase(secret, into: terminal)
                            try await terminal.waitFor("input acknowledged") {
                                $0.contains { $0.hasPrefix("masked") }
                            }
                        }
                    } catch WiFiTableTerminal.PrivacyError.inputEchoed {
                        echoRejected = true
                    }
                    #expect(echoRejected == (mode != "success"))
                    try checkArtifacts(recorder, secret: secret)
                }
            } catch {
                try await session.end()
                throw error
            }
            try await session.end()
        }
    }
#endif
