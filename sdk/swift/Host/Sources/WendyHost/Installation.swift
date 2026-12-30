#if os(macOS) && !WENDY_SDK
    @_spiOnly import CWendyHost
    import Foundation

    /// An installation uses a private, single-use review ticket. Preparing a
    /// second installation invalidates the first review. Only start can write.
    public enum HardwareInstaller {
        /// A command for the user to run on an existing computer without replacing its OS.
        public static func agentCommand(linux: Bool) -> String {
            (try? read(WDInstallAgentCommand(linux ? 1 : 0)).detail) ?? ""
        }

        private static let queue = DispatchQueue(label: "dev.wendy.install", qos: .userInitiated)

        /// Target, release and first-boot choices. Keep this value in memory only.
        public struct Request: Sendable, CustomStringConvertible, CustomDebugStringConvertible {
            public var board, method: String
            public var target = "", version = "", name = "", ssid = "", password = ""
            /// Set only for an explicitly selected passwordless Wi-Fi network.
            /// Leave the SSID empty to skip Wi-Fi provisioning entirely.
            public var openNetwork = false
            /// WendyOS requires explicit consent to start without owner keys or enrollment.
            public var acceptOpenAccess = false
            public var answers: [String: String] = [:]
            public init(board: String, method: String) {
                self.board = board
                self.method = method
            }
            public var description: String { "Installation request for \(board)" }
            public var debugDescription: String { description }
        }

        /// A snapshot of a native operation, safe to keep after the call returns.
        public struct Snapshot: Sendable {
            public let ticket: UInt64
            public let running: Bool
            /// A successful install includes checking the running firmware over native USB.
            public let verifiesStartup: Bool
            public let title, detail, version, question, suggestion: String
            public let options, labels, warnings: [String]
        }

        private static func read(
            _ pointer: UnsafeMutablePointer<WDInstallResult>?
        ) throws -> Snapshot {
            guard let pointer else { throw WendyError(message: "Missing installation result.") }
            defer { WDInstallFree(pointer) }
            let value = pointer.pointee
            try HostSession.check(value.status)
            func list(_ input: WDInstallStrings) -> [String] {
                UnsafeBufferPointer(start: input.items, count: Int(input.count)).map {
                    HostSession.string($0)
                }
            }
            return Snapshot(
                ticket: value.ticket,
                running: value.running != 0,
                verifiesStartup: value.verifiesStartup != 0,
                title: HostSession.string(value.title),
                detail: HostSession.string(value.detail),
                version: HostSession.string(value.version),
                question: HostSession.string(value.question),
                suggestion: HostSession.string(value.suggestion),
                options: list(value.options),
                labels: list(value.labels),
                warnings: list(value.warnings)
            )
        }

        /// Enumerates external media or USB serial targets without selecting one.
        public static func targets(serial: Bool) async throws -> Snapshot {
            try await BlockingWork.run(on: queue) { try read(WDInstallTargets(serial ? 1 : 0)) }
        }

        private static func prepare(_ input: Request, question: Bool) throws -> Snapshot {
            var buffers: [UnsafeMutablePointer<CChar>] = []
            defer { for buffer in buffers { free(buffer) } }
            func copy(_ value: String) throws -> UnsafeMutablePointer<CChar> {
                guard !value.utf8.contains(0), let pointer = strdup(value) else {
                    throw WendyError(message: "Invalid installer input.")
                }
                buffers.append(pointer)
                return pointer
            }
            let entries = try input.answers.sorted(by: { $0.key < $1.key }).map {
                WDInstallAnswer(key: try copy($0.key), value: try copy($0.value))
            }
            return try entries.withUnsafeBufferPointer { entries in
                var request = WDInstallRequest(
                    board: try copy(input.board),
                    method: try copy(input.method),
                    version: try copy(input.version),
                    target: try copy(input.target),
                    name: try copy(input.name),
                    ssid: try copy(input.ssid),
                    password: try copy(input.password),
                    openNetwork: input.openNetwork ? 1 : 0,
                    acceptOpenAccess: input.acceptOpenAccess ? 1 : 0,
                    answers: UnsafeMutablePointer(mutating: entries.baseAddress),
                    count: entries.count
                )
                return try read(question ? WDInstallQuestion(&request) : WDInstallReview(&request))
            }
        }

        /// Resolves one Wendy Lite build question using the pinned firmware configuration.
        ///
        /// Pass the returned version on subsequent calls. Display the title and warnings,
        /// then store the selected option verbatim in `request.answers[snapshot.question]`.
        /// An empty options list requests free text. An empty question ends the sequence.
        /// To revise a choice, discard the answers after it and ask again. The selected
        /// board can change which fields are required and which answers are valid.
        public static func nextQuestion(_ request: Request) async throws -> Snapshot {
            try await BlockingWork.run(on: queue) { try prepare(request, question: true) }
        }

        /// Pins the current target and release. Discard the ticket if any input changes.
        public static func review(_ request: Request) async throws -> Snapshot {
            try await BlockingWork.run(on: queue, unlessCancelled: false) {
                try prepare(request, question: false)
            }
        }

        /// Begins the reviewed operation. Pass the operator's literal confirmation.
        public static func start(ticket: UInt64, confirmation: String) throws {
            guard !confirmation.utf8.contains(0) else {
                throw WendyError(message: "Invalid confirmation.")
            }
            try HostSession.withCString(confirmation) {
                try HostSession.finish(WDInstallStart(ticket, $0))
            }
        }

        /// Throws on failure. Continue observing after a cancellation request until terminal.
        public static func status(ticket: UInt64) throws -> Snapshot {
            try read(WDInstallStatus(ticket))
        }
        /// Requests cancellation without abandoning an outstanding write.
        public static func cancel(ticket: UInt64) { WDInstallCancel(ticket) }
        /// Drops an unused or completed review and its retained credentials.
        public static func discard(ticket: UInt64) { WDInstallDiscard(ticket) }
    }
#endif
