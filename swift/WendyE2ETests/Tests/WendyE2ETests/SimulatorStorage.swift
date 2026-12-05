import Foundation
import WendyE2ETesting

#if os(macOS) || os(Linux)
    import Crypto

    #if os(Linux)
        #if canImport(CDispatch)
            import CDispatch
        #endif
        import CoreFoundation
        import Glibc
    #else
        import Darwin
    #endif

    /// Observe the real release's storage before its first boot and after its last shutdown.
    struct SimulatorStorage {
        struct Identity: Equatable {
            let createdAt: String
            let mac: String
            let device, inode: UInt64
        }

        let name: String
        let root: URL
        static let imageHash = "f4237e58fbded13f661d9c053680ef3622fc0525a7f9fb76df13bb9354e3d762"
        var config: URL { root.appendingPathComponent("config") }
        var machine: URL { config.appendingPathComponent("vms/" + name) }
        var metadataFile: URL { machine.appendingPathComponent("meta.json") }
        var disk: URL { machine.appendingPathComponent("disk.img") }

        init(name: String, parent: URL) throws {
            guard
                name.range(of: #"^e2e-[0-9a-f]{8}-[0-9a-f]{3}$"#, options: .regularExpression)
                    != nil
            else { throw AppTerminalError("Invalid owned simulator name") }
            self.name = name
            root = parent.appendingPathComponent(name)
        }

        var cache: URL {
            root.appendingPathComponent("cache/wendy/os-images/vm-sha256-" + Self.imageHash + ".image")
        }

        // The raw release occupies only the prefix of the grown 16 GiB disk.
        // A short read must fail, while bytes after the release must not enter this digest.
        static func prefixHash(_ url: URL, bytes: UInt64) throws -> String {
            let fd = open(url.path, O_RDONLY | O_CLOEXEC | O_NOFOLLOW | O_NONBLOCK)
            guard fd >= 0 else { throw AppTerminalError("Cannot open simulator image") }
            let handle = FileHandle(fileDescriptor: fd, closeOnDealloc: true)
            defer { try? handle.close() }
            var info = stat()
            guard fstat(fd, &info) == 0, AppsFixtureFiles.isRegular(info.st_mode) else {
                throw AppTerminalError("Simulator image must be a regular file")
            }
            var remaining = bytes
            var hasher = SHA256()
            while remaining > 0 {
                let count = Int(min(remaining, 4 << 20))
                guard let chunk = try handle.read(upToCount: count), !chunk.isEmpty else {
                    throw AppTerminalError("Simulator image ended before its release boundary")
                }
                hasher.update(data: chunk)
                remaining -= UInt64(chunk.count)
            }
            return hasher.finalize().map { String(format: "%02x", $0) }.joined()
        }

        func requireCachedRelease(_ cli: WendyE2ESession) throws {
            let digest = try AppsFixtureFiles.withDirectory(cli, path: root.path) {
                try $0.sha256("cache/wendy/os-images/" + cache.lastPathComponent, limit: 605_715_600)
            }
            guard digest.size == 605_715_600, digest.hex == Self.imageHash else {
                throw AppTerminalError("Cached simulator image differs from the pinned release")
            }
        }

        func stageRelease(_ cli: WendyE2ESession, image: URL) throws {
            guard let work = cli.workingDirectory, mkdir(root.path, 0o700) == 0 else {
                throw AppTerminalError("Cannot create fresh owned simulator root")
            }
            let files = FileManager.default
            try Data(work.utf8).write(to: root.appendingPathComponent("scenario-owner"), options: .withoutOverwriting)
            try requireOwner(work: work)
            for directory in [machine.deletingLastPathComponent(), cache.deletingLastPathComponent()] {
                try files.createDirectory(at: directory, withIntermediateDirectories: true,
                                          attributes: [.posixPermissions: 0o700])
            }
            let note = machine.deletingLastPathComponent().appendingPathComponent("notes.txt")
            try Data(name.utf8).write(to: note, options: .withoutOverwriting)
            try files.copyItem(at: image.resolvingSymlinksInPath(), to: cache)
            try files.setAttributes([.posixPermissions: 0o600], ofItemAtPath: cache.path)
            try requireCachedRelease(cli)
        }

        func requireOwner(work: String) throws {
            var info = stat()
            let marker = root.appendingPathComponent("scenario-owner")
            guard lstat(root.path, &info) == 0, info.st_uid == getuid(),
                info.st_mode & S_IFMT == S_IFDIR, info.st_mode & 0o7777 == 0o700,
                lstat(marker.path, &info) == 0, info.st_uid == getuid(),
                info.st_mode & S_IFMT == S_IFREG, info.st_nlink == 1,
                try String(contentsOf: marker, encoding: .utf8) == work
            else { throw AppTerminalError("Simulator root belongs to another scenario") }
        }

        private func diskStat() throws -> stat {
            var info = stat()
            guard lstat(disk.path, &info) == 0, info.st_uid == getuid(),
                info.st_mode & S_IFMT == S_IFREG, info.st_mode & 0o7777 == 0o600,
                info.st_size == 16 << 30
            else {
                throw AppTerminalError("Unexpected simulator disk identity, size or permissions")
            }
            return info
        }

        func identity() throws -> Identity {
            struct Metadata: Decodable {
                let name, imageSource, imageVersion, arch, mac, createdAt: String
                let diskBytes: Int64
            }
            struct Guest: Decodable { let arch: String }
            let metadata = try Data(contentsOf: metadataFile)
            let meta = try JSONDecoder().decode(Metadata.self, from: metadata)
            let guest = try JSONDecoder().decode(
                Guest.self,
                from: Data(contentsOf: machine.appendingPathComponent("guest-arch.json"))
            )
            guard meta.name == name, meta.imageSource == "release", meta.imageVersion == "0.21.0",
                meta.arch == "arm64", guest.arch == meta.arch,
                meta.diskBytes == 16 << 30, !meta.createdAt.isEmpty,
                meta.mac.range(
                    of: #"^(?:[a-fA-F0-9]{2}:){5}[a-fA-F0-9]{2}$"#,
                    options: .regularExpression
                ) != nil,
                let first = UInt8(meta.mac.prefix(2), radix: 16), first & 3 == 2
            else { throw AppTerminalError("Unexpected created simulator metadata") }
            var efi = stat()
            guard lstat(machine.appendingPathComponent("efivars.fd").path, &efi) == 0,
                efi.st_mode & S_IFMT == S_IFREG,
                efi.st_size == 64 << 20
            else { throw AppTerminalError("Missing or incorrect EFI variables") }
            let info = try diskStat()
            return Identity(
                createdAt: meta.createdAt,
                mac: meta.mac,
                device: UInt64(info.st_dev),
                inode: UInt64(info.st_ino)
            )
        }

        func changeTime() throws -> [Int] {
            let info = try diskStat()
            #if os(Linux)
                let time = info.st_ctim
            #else
                let time = info.st_ctimespec
            #endif
            return [time.tv_sec, time.tv_nsec]
        }

        func run(
            _ cli: WendyE2ESession,
            _ args: [String],
            exits: Set<Int> = [0],
            timeout: Int = 30
        ) async throws -> WendyE2EShellResult {
            let files = FileManager.default
            guard let work = cli.workingDirectory, let bin = WendyE2EEnvironment.cliBinDirectory,
                bin.hasPrefix("/")
            else {
                throw AppTerminalError(
                    "Missing scenario working directory or absolute CLI binary directory"
                )
            }
            try requireOwner(work: work)
            // Resolve PATH inside the scenario so simulator commands use the same qualified CLI.
            let search = try await cli.run(
                executable: "/usr/bin/printenv",
                arguments: ["PATH"],
                timeoutSeconds: 5
            )
            try search.requireSuccess()
            let path = search.stdout.trimmingCharacters(in: .newlines)
            let binary = URL(fileURLWithPath: bin).appendingPathComponent("wendy")
                .resolvingSymlinksInPath()
            let found = path.split(separator: ":").map {
                URL(fileURLWithPath: String($0)).appendingPathComponent("wendy")
            }.first { files.isExecutableFile(atPath: $0.path) }
            guard found?.resolvingSymlinksInPath() == binary else {
                throw AppTerminalError("Simulator CLI differs from the qualified executable")
            }
            var environment = [
                "HOME": root.path, "WENDY_CONFIG_DIR": config.path,
                "XDG_CACHE_HOME": root.appendingPathComponent("cache").path,
                "PATH": path, "WENDY_NO_UPDATE_CHECK": "1", "WENDY_ANALYTICS": "false",
                "WENDY_RUN_NO_CLOUD_FALLBACK": "1",
                "WENDY_SECRET_STORE": "file", "CI": "1", "NO_COLOR": "1",
            ]
            if let native = cli.env["GOCOVERDIR"] { environment["GOCOVERDIR"] = native }
            let journal = URL(fileURLWithPath: work).appendingPathComponent(
                "simulator-commands.jsonl"
            )
            if !files.fileExists(atPath: journal.path) {
                try Data().write(to: journal, options: .withoutOverwriting)
            }
            let handle = try FileHandle(forWritingTo: journal)
            defer { try? handle.close() }
            try handle.seekToEnd()
            try handle.write(contentsOf: JSONEncoder().encode(["args": args]) + Data([10]))
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["-i", "--chdir", root.path]
                    + environment.sorted { $0.key < $1.key }.map { "\($0.key)=\($0.value)" }
                    + [binary.path] + args,
                timeoutSeconds: timeout,
                requireUTF8: true
            )
            guard !result.timedOut, let exit = result.status.exitCode, exits.contains(exit) else {
                throw AppTerminalError(
                    "Simulator command returned \(result.status), expected \(exits.sorted())"
                )
            }
            return result
        }

        enum InventoryState: Equatable {
            case removed, stopped, running(Int32)
        }

        func inventory(_ cli: WendyE2ESession, _ state: InventoryState) async throws {
            let result = try await run(cli, ["vm", "list", "--json"])
            try verifyInventory(Data(result.stdout.utf8), state)
        }

        func verifyInventory(_ data: Data, _ state: InventoryState) throws {
            struct Entry: Decodable {
                let name, version, source, arch, state: String
                let pid: Int?
                let address: String?
            }
            let rows = try JSONDecoder().decode([Entry].self, from: data)
            if state == .removed {
                guard rows.isEmpty else {
                    throw AppTerminalError("Removed simulator remains in inventory")
                }
            } else {
                let pid: Int?
                if case .running(let value) = state { pid = Int(value) } else { pid = nil }
                guard rows.count == 1, let entry = rows.first, entry.name == name,
                    entry.version == "0.21.0", entry.source == "release",
                    entry.arch == "arm64", entry.state == (pid == nil ? "stopped" : "running"), entry.pid == pid,
                    entry.address == (pid == nil ? nil : "127.0.0.1:25151")
                else {
                    throw AppTerminalError("Incorrect simulator inventory")
                }
            }
        }

        func create(_ cli: WendyE2ESession) async throws -> Identity {
            let args = [
                "vm", "create", name, "--profile", "generic", "--arch", "arm64", "--version",
                "0.21.0", "--disk", "16",
            ]
            _ = try await run(cli, args, timeout: 180)
            let saved = try identity()
            try await inventory(cli, .stopped)
            // A refused create cannot change even the serialized metadata. A boot can
            // record the last bound Agent port and learned hostname.
            let beforeDuplicate = try Data(contentsOf: metadataFile)
            let modified = try changeTime()
            let error = try await run(cli, args, exits: [1]).readableStderr
            guard error.contains("already exists"), error.contains(name),
                try changeTime() == modified, try Data(contentsOf: metadataFile) == beforeDuplicate,
                try identity() == saved
            else {
                throw AppTerminalError(
                    "Duplicate create altered the simulator or omitted the original error"
                )
            }
            return saved
        }

        func remove(_ cli: WendyE2ESession, original: Identity) async throws {
            guard try identity() == original else {
                throw AppTerminalError("Simulator storage changed across boots")
            }
            _ = try await run(cli, ["vm", "rm", name])
            try await inventory(cli, .removed)
            var info = stat()
            let note = machine.deletingLastPathComponent().appendingPathComponent("notes.txt")
            guard lstat(machine.path, &info) == -1, errno == ENOENT,
                try String(contentsOf: note, encoding: .utf8) == name
            else {
                throw AppTerminalError("Removal affected the wrong simulator store entry")
            }
            try requireCachedRelease(cli)
        }
    }
#endif
