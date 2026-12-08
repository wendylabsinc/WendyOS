#if os(macOS) || os(Linux)
    import Foundation
    import WendyE2ETesting

    #if os(Linux)
        #if canImport(CDispatch)
            import CDispatch
        #endif
        import CoreFoundation
        import Glibc
    #else
        import Darwin
    #endif

    /// A single empty containerd instance, owned independently of either Agent.
    actor DevCloudPrivateStore {
        struct Identity: Equatable, Codable {
            let device: UInt64
            let inode: UInt64
            let uid: UInt32

            enum CodingKeys: String, CodingKey {
                case device = "dev"
                case inode = "ino"
                case uid
            }

            init(_ url: URL, socket: Bool = false) throws {
                var info = stat()
                guard lstat(url.path, &info) == 0, info.st_uid == getuid(),
                    info.st_mode & S_IFMT == (socket ? S_IFSOCK : S_IFDIR),
                    socket || info.st_mode & 0o7777 == 0o700
                else { throw AppTerminalError("Expected owned private runtime path") }
                device = UInt64(info.st_dev)
                inode = UInt64(info.st_ino)
                uid = info.st_uid
            }
        }

        typealias Inventory = [String: [String: Int]]

        private struct Receipt: Encodable {
            let role = "fixture-containerd"
            let nativeCapture = false
            var missingTools: [String] = []
            var privateState: String?
            var directoryIdentity: Identity?
            var socketIdentity: Identity?
            var binarySHA256: [String: String] = [:]
            var pid: Int32?
            var startTicks: UInt64?
            var emptyBefore: Inventory?
            var emptyAfter: Inventory?
            var inspectionFailed: Bool?
            // Unknown until the daemon has positively exited on the requested TERM.
            var forcedCleanup: Bool?
            var exit: Int32?
            var cleanShutdown = false
            var privateStateRemoved = false
        }

        private let cli: WendyE2ESession
        private let receiptURL: URL
        private let files = FileManager.default
        private let searchPath: String
        private var facts = Receipt()
        private var child: WendyE2ELiveProcess?
        private var ctr: String?

        init(
            cli: WendyE2ESession,
            receipt: URL,
            searchPath: String = ProcessInfo.processInfo.environment["PATH"] ?? "/usr/sbin:/usr/bin:/sbin:/bin"
        ) throws {
            self.cli = cli
            receiptURL = receipt
            self.searchPath = searchPath
            guard !FileManager.default.fileExists(atPath: receipt.path) else {
                throw AppTerminalError("Prior private runtime receipt exists")
            }
        }

        private func save() throws {
            try JSONEncoder().encode(facts).write(to: receiptURL, options: .atomic)
        }

        static func tool(_ name: String, on searchPath: String) -> String? {
            for dir in searchPath.split(separator: ":") where dir.hasPrefix("/") {
                let url = URL(fileURLWithPath: String(dir)).appendingPathComponent(name)
                    .resolvingSymlinksInPath()
                var info = stat()
                if stat(url.path, &info) == 0, AppsFixtureFiles.isRegular(info.st_mode),
                    FileManager.default.isExecutableFile(atPath: url.path)
                {
                    return url.path
                }
            }
            return nil
        }

        private var root: URL {
            get throws {
                guard let path = facts.privateState else {
                    throw AppTerminalError("No owned store")
                }
                let url = URL(fileURLWithPath: path)
                guard try Identity(url) == facts.directoryIdentity else {
                    throw AppTerminalError("Store identity changed")
                }
                return url
            }
        }

        var socket: URL {
            get throws { try root.appendingPathComponent("c.sock") }
        }

        private var environment: [String: String] {
            get throws {
                Self.processEnvironment(
                    path: searchPath,
                    home: try root.appendingPathComponent("home").path
                )
            }
        }

        static func processEnvironment(path: String, home: String) -> [String: String] {
            ["PATH": path, "HOME": home]
        }

        static func makePrivateRuntimeRoot() throws -> URL {
            var template = Array("/tmp/wdy-ctr-XXXXXX".utf8CString)
            guard mkdtemp(&template) != nil else { throw POSIXError(.EIO) }
            return URL(
                fileURLWithPath: String(
                    decoding: template.dropLast().map { UInt8(bitPattern: $0) },
                    as: UTF8.self
                )
            ).resolvingSymlinksInPath()
        }

        static func removeOwnedStore(
            at url: URL,
            expectedIdentity: Identity,
            mountInfo: String
        ) throws {
            guard try Identity(url) == expectedIdentity else {
                throw AppTerminalError("Store identity changed")
            }
            for row in mountInfo.split(separator: "\n") {
                let fields = row.split(separator: " ")
                guard fields.count > 5, fields[4] != Substring(url.path),
                    !fields[4].hasPrefix(url.path + "/")
                else {
                    throw AppTerminalError(
                        "Private runtime mount remains or mount inventory is incomplete"
                    )
                }
            }
            try FileManager.default.removeItem(at: url)
        }

        func start() async throws {
            guard facts.privateState == nil else {
                throw AppTerminalError("Private store already started")
            }
            let names = ["containerd", "ctr"]
            var tools: [String: String] = [:]
            for name in names { tools[name] = Self.tool(name, on: searchPath) }
            facts.missingTools = names.filter { tools[$0] == nil }
            try save()
            guard let daemon = tools["containerd"], let client = tools["ctr"] else {
                throw AppTerminalError("Private runtime needs " + facts.missingTools.joined(separator: ", "))
            }
            ctr = client
            let url = try Self.makePrivateRuntimeRoot()
            facts.privateState = url.path
            facts.directoryIdentity = try Identity(url)
            try save()
            for name in ["root", "state", "home"] {
                try files.createDirectory(
                    at: url.appendingPathComponent(name),
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
            }
            let config = url.appendingPathComponent("containerd.toml")
            guard
                files.createFile(
                    atPath: config.path,
                    contents: Data(
                        "version = 2\ndisabled_plugins = [\"io.containerd.grpc.v1.cri\"]\n".utf8
                    ),
                    attributes: [.posixPermissions: 0o600]
                )
            else { throw AppTerminalError("Cannot write private runtime config") }
            let socket = try self.socket
            guard socket.path.utf8.count < 100 else {
                throw AppTerminalError("Private socket path too long")
            }
            for (name, path) in [("containerd", daemon), ("ctr", client)] {
                let result = try await cli.run(
                    executable: "/usr/bin/sha256sum",
                    arguments: [path],
                    environment: environment,
                    timeoutSeconds: 5
                )
                try result.requireSuccess()
                guard let hash = result.stdout.split(separator: " ").first, hash.count == 64,
                    hash.allSatisfy({ $0.isHexDigit })
                else { throw AppTerminalError("Missing runtime binary hash") }
                facts.binarySHA256[name] = String(hash)
            }
            let process = try await cli.startProcess(
                executable: daemon,
                arguments: [
                    "--config", config.path, "--address", socket.path,
                    "--root", url.appendingPathComponent("root").path, "--state",
                    url.appendingPathComponent("state").path,
                ],
                environment: environment,
                timeoutSeconds: 300,
                terminationGraceSeconds: 15,
                recording: .privateCommand
            )
            child = process
            let pid = await process.pid
            facts.pid = pid
            facts.startTicks = try HTTPAppFixture.taskStartTicks(Int(pid))
            try save()
            let deadline = ContinuousClock.now.advanced(by: .seconds(15))
            while true {
                let result = try await inspect(["version"], timeout: 2)
                if result.status.isSuccess { break }
                guard ContinuousClock.now < deadline,
                    try HTTPAppFixture.taskStartTicks(Int(pid)) == facts.startTicks
                else {
                    throw AppTerminalError("Private containerd unavailable")
                }
                try await Task.sleep(for: .milliseconds(50))
            }
            guard try files.destinationOfSymbolicLink(atPath: "/proc/\(pid)/exe") == daemon else {
                throw AppTerminalError("Unexpected containerd executable")
            }
            facts.socketIdentity = try Identity(socket, socket: true)
            facts.emptyBefore = try await emptyInventory()
            try save()
        }

        private func inspect(
            _ arguments: [String],
            timeout: Int = 5
        ) async throws -> WendyE2EShellResult {
            guard let ctr else { throw AppTerminalError("Missing owned containerd client") }
            return try await cli.run(
                executable: ctr,
                arguments: ["--address", try socket.path] + arguments,
                environment: environment,
                timeoutSeconds: timeout,
                requireUTF8: true,
                recording: .privateCommand
            )
        }

        func emptyInventory() async throws -> Inventory {
            guard let pid = facts.pid,
                try HTTPAppFixture.taskStartTicks(Int(pid)) == facts.startTicks,
                try Identity(socket, socket: true) == facts.socketIdentity
            else { throw AppTerminalError("Private runtime changed") }
            let namespaces = try await inspect(["namespaces", "list", "-q"])
            try namespaces.requireSuccess()
            var inventory: Inventory = [:]
            for name in namespaces.stdout.split(separator: "\n").map(String.init) {
                guard inventory[name] == nil else {
                    throw AppTerminalError("Duplicate runtime namespace")
                }
                for kind in ["containers", "images", "tasks", "leases"] {
                    let result = try await inspect(["--namespace", name, kind, "list", "-q"])
                    try result.requireSuccess()
                    guard result.stdout.isEmpty else {
                        throw AppTerminalError("Private runtime still contains " + kind)
                    }
                    inventory[name, default: [:]][kind] = 0
                }
            }
            return inventory
        }

        /// These daemons stop on a requested SIGTERM. Verify their exit and the
        /// supervisor's completed group drain without calling it a spontaneous exit.
        static func stopDaemon(_ process: WendyE2ELiveProcess) async throws -> Int32 {
            let pid = await process.pid
            guard pid > 1 else { throw AppTerminalError("Invalid daemon process group") }
            try await process.signal(SIGTERM, deadline: .now.advanced(by: .seconds(2)))
            let exit = try await process.wait(deadline: .now.advanced(by: .seconds(15)))
            try await process.cleanup()
            guard exit.pid == pid, exit.isSuccess, kill(-pid, 0) == -1, errno == ESRCH else {
                throw AppTerminalError("Daemon failed to exit successfully and drain its group")
            }
            return exit.code
        }

        struct StopOutcome: Sendable {
            let inventory: Inventory?
            let inspectionError: (any Error)?
            let exit: Int32
        }

        static func inspectThenStop(
            inspect: @Sendable () async throws -> Inventory,
            stop: @Sendable () async throws -> Int32
        ) async throws -> StopOutcome {
            var inventory: Inventory?
            var inspectionError: (any Error)?
            do {
                inventory = try await inspect()
            } catch {
                inspectionError = error
            }
            return StopOutcome(inventory: inventory, inspectionError: inspectionError,
                exit: try await stop())
        }

        func stop() async throws {
            guard let process = child else { return }
            let outcome: StopOutcome
            do {
                outcome = try await Self.inspectThenStop(
                    inspect: { try await self.emptyInventory() },
                    stop: { try await Self.stopDaemon(process) }
                )
            } catch {
                // Even a failed inspection or shutdown must reap the owned process group.
                try await process.cleanup()
                child = nil
                try save()
                throw error
            }
            facts.emptyAfter = outcome.inventory
            facts.inspectionFailed = outcome.inspectionError != nil
            facts.exit = outcome.exit
            facts.forcedCleanup = false
            child = nil
            facts.cleanShutdown = outcome.inspectionError == nil
            try save()
            if let inspectionError = outcome.inspectionError { throw inspectionError }
        }

        func remove() throws {
            guard !facts.privateStateRemoved, facts.privateState != nil else { return }
            guard child == nil, facts.pid == nil || facts.cleanShutdown
            else {
                throw AppTerminalError("Unconfirmed runtime shutdown; preserve private state")
            }
            let mounts = try String(contentsOfFile: "/proc/self/mountinfo", encoding: .utf8)
            guard let path = facts.privateState, let identity = facts.directoryIdentity else {
                throw AppTerminalError("No owned private runtime identity")
            }
            try Self.removeOwnedStore(
                at: URL(fileURLWithPath: path),
                expectedIdentity: identity,
                mountInfo: mounts
            )
            facts.privateStateRemoved = true
            try save()
        }
    }
#endif
