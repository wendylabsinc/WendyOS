#if os(macOS)
    import AppKit
    import Darwin
    import SwiftUI
    import SwiftTerm

    /// SwiftTerm 1.18 ignores waitpid's return value and can report an initialized
    /// zero before the child is waitable. Keep its real PTY, but independently
    /// observe the command's status before its wrapper exits. No terminal output
    /// is parsed and command arguments never become shell source.
    @MainActor
    final class InstallerExitReceipt {
        let directory: URL
        let nonce = UUID().uuidString
        private let directoryFD: Int32
        private let directoryDevice: dev_t
        private let directoryInode: ino_t

        init() throws {
            directory = FileManager.default.temporaryDirectory.appendingPathComponent(
                "wendy-installer-exit-\(UUID().uuidString)",
                isDirectory: true
            )
            try FileManager.default.createDirectory(
                at: directory,
                withIntermediateDirectories: false,
                attributes: [.posixPermissions: 0o700]
            )
            let fd = Darwin.open(directory.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard fd >= 0 else {
                _ = rmdir(directory.path)
                throw POSIXError(.EIO)
            }
            var metadata = stat()
            guard fstat(fd, &metadata) == 0, metadata.st_uid == getuid(),
                metadata.st_mode & 0o777 == 0o700
            else {
                Darwin.close(fd)
                throw POSIXError(.EACCES)
            }
            directoryFD = fd
            directoryDevice = metadata.st_dev
            directoryInode = metadata.st_ino
        }

        deinit { Darwin.close(directoryFD) }

        func arguments(executable: String, arguments: [String]) -> [String] {
            let script = """
                receipt=$1
                nonce=$2
                shift 2
                "$@"
                status=$?
                (umask 077; set -C; printf '%s:%s\\n' "$nonce" "$status" > "$receipt") || exit 125
                exit "$status"
                """
            return [
                "-c", script, "wendy-installer", directory.appendingPathComponent("status").path,
                nonce, executable,
            ] + arguments
        }

        func exitStatus() -> Int32? {
            let fd = openat(directoryFD, "status", O_RDONLY | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK)
            guard fd >= 0 else { return nil }
            defer { Darwin.close(fd) }
            var metadata = stat()
            guard fstat(fd, &metadata) == 0, metadata.st_mode & S_IFMT == S_IFREG,
                metadata.st_uid == getuid(), metadata.st_mode & 0o777 == 0o600,
                metadata.st_nlink == 1, metadata.st_size > 0, metadata.st_size <= 64
            else { return nil }
            var bytes = [UInt8](repeating: 0, count: 65)
            let count = Darwin.read(fd, &bytes, bytes.count)
            guard count == metadata.st_size,
                let text = String(bytes: bytes.prefix(count), encoding: .utf8),
                text.hasPrefix(nonce + ":"), text.hasSuffix("\n")
            else { return nil }
            let status = String(text.dropFirst(nonce.count + 1).dropLast())
            guard let value = Int32(status), (0...255).contains(value), String(value) == status
            else {
                return nil
            }
            return value
        }

        func remove() {
            // Never recursively remove a path which could have been replaced.
            // The retained directory descriptor always names only this receipt.
            _ = unlinkat(directoryFD, "status", 0)
            var metadata = stat()
            if lstat(directory.path, &metadata) == 0,
                metadata.st_dev == directoryDevice, metadata.st_ino == directoryInode,
                metadata.st_mode & S_IFMT == S_IFDIR
            {
                _ = rmdir(directory.path)
            }
        }
    }

    @MainActor
    final class InstallSession: NSObject, ObservableObject, LocalProcessTerminalViewDelegate {
        static let shared = InstallSession()
        @Published var board: InstallBoard = .pi5 { didSet { invalidateVerification() } }
        @Published var method: InstallMethod = .sd
        @Published var page = 0
        @Published var running = false
        @Published var result: String?
        @Published var installed = false
        @Published private(set) var verified = false
        @Published private(set) var verifying = false
        @Published private(set) var verificationError: String?

        private func invalidateVerification() {
            verified = false
            verificationError = nil
        }
        @Published var terminal: LocalProcessTerminalView?
        @Published var error: String?
        @Published var address = "" { didSet { invalidateVerification() } }
        @Published var version = "" { didSet { invalidateVerification() } }
        @Published var requireEnrollment = false { didSet { invalidateVerification() } }
        var exitReceipt: InstallerExitReceipt?
        var guide: InstallGuide { InstallGuide(board: board, method: method) }

        func select(_ board: InstallBoard) {
            guard !running else { return }
            self.board = board
            method = board.methods[0]
        }
        func reset() {
            guard !running else { return }
            terminal = nil
            installed = false
            verified = false
            result = nil
            error = nil
            page = 0
            address = ""
            version = ""
            requireEnrollment = false
        }
        func install() {
            guard !running, board.methods.contains(method) else { return }
            guard let executable = bundledInstaller else {
                error = installerUnavailableMessage
                return
            }
            launch(executable: executable.path, arguments: guide.arguments)
        }

        struct BootRequest: Equatable {
            let address: String
            let deviceType: String?
            let version: String?
            let requireEnrollment: Bool
        }

        var bootRequest: BootRequest? {
            let host = address.trimmingCharacters(in: .whitespacesAndNewlines)
            let release = version.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !host.isEmpty, board == .other || !release.isEmpty else { return nil }
            return BootRequest(
                address: host, deviceType: board == .other ? nil : board.rawValue,
                version: board == .other ? nil : release, requireEnrollment: requireEnrollment
            )
        }

        func verify(using check: (BootRequest) async throws -> Void = { request in
            try await GoClient.shared.verifyFirstBoot(
                at: request.address, deviceType: request.deviceType, osVersion: request.version,
                requireEnrollment: request.requireEnrollment
            )
        }) async {
            guard !running, let request = bootRequest else { return }
            invalidateVerification()
            verifying = true
            running = true
            defer {
                verifying = false
                running = false
            }
            do {
                try await check(request)
                guard request == bootRequest, !Task.isCancelled else { return }
                verified = true
            } catch {
                guard request == bootRequest, !Task.isCancelled else { return }
                verificationError = error.localizedDescription
            }
        }

        var menuTitle: String {
            if verifying { return "Show first-boot check" }
            if running { return "Show running installer" }
            return bundledInstaller == nil ? "Verify an existing installation" : "Install or verify Wendy"
        }

        var standalone: Bool {
            Bundle.main.url(forResource: "WendyCLI", withExtension: "disabled") != nil
        }

        var bundledInstaller: URL? {
            guard !standalone, let executable = Bundle.main.executableURL?
                .deletingLastPathComponent().appendingPathComponent("wendy"),
                FileManager.default.isExecutableFile(atPath: executable.path)
            else { return nil }
            return executable
        }

        var installerUnavailableMessage: String {
            standalone
                ? "This build omits the hardware installer. Use the installation guide or a build with the bundled Wendy CLI."
                : "The bundled Wendy installer is missing. Rebuild or reinstall the macOS app."
        }

        // No shell interpolation, no password capture, and no automatic responses to
        // target/erase prompts. The existing CLI owns those interactions in its PTY.
        func launch(executable: String, arguments: [String]) {
            guard !running else { return }
            let receipt: InstallerExitReceipt
            do {
                receipt = try InstallerExitReceipt()
            } catch {
                self.error = "The installer exit record could not be created. No write was started."
                return
            }
            exitReceipt = receipt
            error = nil
            result = nil
            invalidateVerification()
            installed = false
            let view = LocalProcessTerminalView(frame: NSRect(x: 0, y: 0, width: 780, height: 420))
            view.font = .monospacedSystemFont(ofSize: 12, weight: .regular)
            view.processDelegate = self
            terminal = view
            running = true
            page = 2
            // The terminal starts with an explicit frame and forwards later
            // layout changes to the PTY through SwiftTerm.
            view.startProcess(
                executable: "/bin/sh",
                args: receipt.arguments(executable: executable, arguments: arguments),
                environment: Self.environment(),
                currentDirectory: NSHomeDirectory()
            )
            // PTY EOF can clear SwiftTerm.running before its exit callback is
            // delivered for a fast child. Only a missing child PID means the
            // fork failed; otherwise the callback must judge the real receipt.
            if view.process.shellPid <= 0 {
                running = false
                error = "The installer could not start. No write was started."
                receipt.remove()
                exitReceipt = nil
            }
            view.window?.makeFirstResponder(view)
        }

        static func environment(
            source: [String: String] = ProcessInfo.processInfo.environment
        ) -> [String] {
            // Do not inherit an agent target, CI settings, or shell startup scripts.
            var env = source.filter {
                [
                    "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "LC_CTYPE", "SSH_AUTH_SOCK",
                    "XDG_CACHE_HOME", "WENDY_CONFIG_DIR", "WENDY_ANALYTICS", "HTTP_PROXY",
                    "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
                ].contains(
                    $0.key
                )
            }
            env["PATH"] = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
            env["WENDY_DESKTOP_INSTALLER"] = "1"
            env["TERM"] = "xterm-256color"
            env["COLORTERM"] = "truecolor"
            env["LANG"] = env["LANG"] ?? "en_US.UTF-8"
            return env.sorted { $0.key < $1.key }.map { "\($0.key)=\($0.value)" }
        }
        func interrupt() {
            guard running, !verifying else { return }
            guard let terminal else { return }
            terminal.send(source: terminal, data: [3][...])
        }
        nonisolated func sizeChanged(source: LocalProcessTerminalView, newCols: Int, newRows: Int) {
        }
        nonisolated func setTerminalTitle(source: LocalProcessTerminalView, title: String) {}
        nonisolated func hostCurrentDirectoryUpdate(source: TerminalView, directory: String?) {}
        nonisolated func processTerminated(source: TerminalView, exitCode: Int32?) {
            // LocalProcessTerminalView uses SwiftTerm's default main queue.
            let sourceID = ObjectIdentifier(source)
            MainActor.assumeIsolated {
                // Accept one completion for the active process. A duplicate
                // notification after it was reaped must not replace failure
                // or unknown status with a zero-initialized exit status.
                guard self.running, !self.verifying, self.terminal.map(ObjectIdentifier.init) == sourceID else {
                    return
                }
                self.running = false
                let commandStatus = self.exitReceipt?.exitStatus()
                self.exitReceipt?.remove()
                self.exitReceipt = nil
                if exitCode == 0 && commandStatus == 0 {
                    self.installed = true
                    self.result = "Installer finished. Follow the boot steps, then verify the device."
                } else {
                    self.result = "Installation did not finish successfully. Review the output before retrying; the target may have been partially written."
                }
            }
        }
    }

    struct InstallTerminal: NSViewRepresentable {
        let terminal: LocalProcessTerminalView
        func makeNSView(context: Context) -> LocalProcessTerminalView { terminal }
        func updateNSView(_ nsView: LocalProcessTerminalView, context: Context) {}
    }
#endif
