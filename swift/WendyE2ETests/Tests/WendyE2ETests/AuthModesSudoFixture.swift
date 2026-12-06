#if os(Linux)
    import Foundation
    import Glibc
    import Testing
    import WendyE2ETesting

    /// The external provisioner owns two private home mounts and their namespace.
    /// All product calls use the real invoking UID or actual sudo -H. Core tools
    /// inspect only the declared private files; private bytes never enter a result.
    actor AuthModesSudoFixture {
        struct Descriptor: Decodable, Sendable {
            let disposable: Bool
            let ordinaryPrefix, elevatedPrefix: [String]
            let invokingHome, rootHome, privateUserSource, privateRootSource: String
        }
        struct File: Codable, Equatable, Sendable {
            let device, inode, uid, gid, mode, size: UInt64
            let sha256: String
        }
        struct ReturnedFile: Codable, Sendable {
            let name: String
            let device, inode, size: UInt64
            let beforeUID, afterUID, afterMode: UInt32
            let sha256: String
            let descriptorBound: Bool
        }
        struct Invocation: Codable, Sendable {
            let command: [String]
            let elevated: Bool
            let exit: Int?
            let actualPID: Int32?
            let imported, deduplicatedMetadata: [String]
            let ordinaryUIDReadAndHashVerified: Bool
            let returnedFiles: [ReturnedFile]
        }
        enum Failure: Error { case invalidScope, malformedCapture, incompleteCapture, changedFile }
        let cli: WendyE2ESession
        let descriptor: Descriptor
        let artifacts: URL
        let binary: String
        let native: URL?
        private var originalDirectories: Set<String> = []
        private var observations: [Invocation] = []
        private var binaryHash = ""
        private var qualified = false
        private var profiles: [String] = []
        private var returnedFiles: [ReturnedFile] = []

        init(cli: WendyE2ESession, artifacts: URL) throws {
            guard cli.machine.isLocal, geteuid() != 0,
                WendyE2EEnvironment.isolation != .none,
                let path = ProcessInfo.processInfo.environment["WENDY_E2E_AUTH_MODES_SUDO_FIXTURE"]
            else { throw Failure.invalidScope }
            guard let passwd = getpwuid(geteuid()) else { throw Failure.invalidScope }
            descriptor = try JSONDecoder().decode(
                Descriptor.self,
                from: Data(contentsOf: URL(fileURLWithPath: path))
            )
            guard descriptor.disposable, descriptor.rootHome == "/root",
                descriptor.invokingHome == String(cString: passwd.pointee.pw_dir),
                descriptor.invokingHome != descriptor.rootHome,
                !descriptor.ordinaryPrefix.isEmpty, !descriptor.elevatedPrefix.isEmpty,
                descriptor.ordinaryPrefix[0].hasPrefix("/"),
                descriptor.elevatedPrefix[0].hasPrefix("/"),
                [descriptor.privateUserSource, descriptor.privateRootSource].allSatisfy({
                    !$0.isEmpty && !$0.contains(where: \.isWhitespace)
                })
            else { throw Failure.invalidScope }
            self.cli = cli
            self.artifacts = artifacts
            binary =
                (WendyE2EEnvironment.cliBinDirectory ?? AuthModesFixture.root + "/go/bin")
                + "/wendy"
            native = cli.env["GOCOVERDIR"].map { URL(fileURLWithPath: $0) }
            if let native {
                try #require(
                    native.deletingLastPathComponent().deletingLastPathComponent()
                        .standardizedFileURL == artifacts.standardizedFileURL
                )
                try #require(
                    (try FileManager.default.attributesOfItem(atPath: native.path)[.ownerAccountID]
                        as? NSNumber)?.uint32Value == geteuid()
                )
            }
        }

        private func execute(
            _ prefix: [String],
            _ arguments: [String],
            cover: URL? = nil
        ) async throws -> WendyE2EShellResult {
            var environment = [
                "HOME": descriptor.invokingHome,
                "PATH": ProcessInfo.processInfo.environment["PATH"] ?? "/usr/bin:/bin",
            ]
            if let cover = cover ?? native { environment["GOCOVERDIR"] = cover.path }
            let result = try await cli.run(
                executable: prefix[0],
                arguments: Array(prefix.dropFirst()) + arguments,
                environment: environment,
                timeoutSeconds: 20,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(Data(result.stdout.utf8), Data(result.stderr.utf8))
            guard !result.timedOut else { throw AuthModesDirectCLI.ObservationError.timeout }
            return result
        }

        private func tool(_ elevated: Bool, _ arguments: [String]) async throws -> String {
            let result = try await execute(
                elevated ? descriptor.elevatedPrefix : descriptor.ordinaryPrefix,
                arguments
            )
            try result.requireSuccess()
            try #require(result.stderr.isEmpty)
            return result.stdout
        }

        private func exists(_ path: String, elevated: Bool = true) async throws -> Bool {
            let result = try await execute(
                elevated ? descriptor.elevatedPrefix : descriptor.ordinaryPrefix,
                ["/usr/bin/test", "-e", path]
            )
            try #require(result.stdout.isEmpty && result.stderr.isEmpty)
            guard result.status.exitCode == 0 || result.status.exitCode == 1 else {
                throw Failure.invalidScope
            }
            return result.status.isSuccess
        }

        private func file(_ path: String, elevated: Bool = true) async throws -> File {
            let line = try await tool(
                elevated,
                ["/usr/bin/stat", "--printf=%d %i %u %g %a %s %f\n", "--", path]
            )
            let fields = line.trimmingCharacters(in: .newlines).split(separator: " ", maxSplits: 6)
                .map(String.init)
            try #require(
                fields.count == 7
                    && (UInt32(fields[6], radix: 16).map { $0 & 0o170000 == 0o100000 } ?? false)
            )
            let numbers = try fields.prefix(6).enumerated().map { index, value in
                try #require(UInt64(value, radix: index == 4 ? 8 : 10))
            }
            let hash = try await tool(elevated, ["/usr/bin/sha256sum", "--", path])
            let digest = String(hash.prefix(64))
            try #require(
                digest.count == 64 && digest.allSatisfy(\.isHexDigit)
                    && hash == digest + "  " + path + "\n"
            )
            return File(
                device: numbers[0],
                inode: numbers[1],
                uid: numbers[2],
                gid: numbers[3],
                mode: numbers[4],
                size: numbers[5],
                sha256: digest
            )
        }

        func prepare() async throws {
            for elevated in [false, true] {
                let expectedUID = elevated ? "0\n" : String(geteuid()) + "\n"
                let actualUID = try await tool(elevated, ["/usr/bin/id", "-u"])
                try #require(actualUID == expectedUID)
                let actualHome = try await tool(elevated, ["/usr/bin/printenv", "HOME"])
                try #require(
                    actualHome == (elevated ? descriptor.rootHome : descriptor.invokingHome) + "\n"
                )
                if let native {
                    let capture = try await tool(elevated, ["/usr/bin/printenv", "GOCOVERDIR"])
                    try #require(capture == native.path + "\n")
                }
                let unset = try await execute(
                    elevated ? descriptor.elevatedPrefix : descriptor.ordinaryPrefix,
                    ["/usr/bin/printenv", "WENDY_CONFIG_DIR"]
                )
                try #require(
                    unset.status.exitCode == 1 && unset.stdout.isEmpty && unset.stderr.isEmpty
                )
            }
            let sudoUID = try await tool(true, ["/usr/bin/printenv", "SUDO_UID"])
            try #require(sudoUID == String(geteuid()) + "\n")
            let ordinaryMount = try await tool(false, ["/usr/bin/readlink", "/proc/self/ns/mnt"])
            let elevatedMount = try await tool(true, ["/usr/bin/readlink", "/proc/self/ns/mnt"])
            let outer = try FileManager.default.destinationOfSymbolicLink(
                atPath: "/proc/self/ns/mnt"
            )
            try #require(ordinaryMount == elevatedMount)
            try #require(
                AuthModesSeedFixture.privateNamespace(
                    "mnt",
                    current: ordinaryMount.trimmingCharacters(in: .newlines),
                    outer: outer
                )
            )
            for elevated in [false, true] {
                let mounts = try await tool(elevated, ["/usr/bin/cat", "/proc/self/mountinfo"])
                for (home, source) in [
                    (descriptor.invokingHome, descriptor.privateUserSource),
                    (descriptor.rootHome, descriptor.privateRootSource),
                ] {
                    let matching = mounts.split(whereSeparator: \.isNewline).filter { line in
                        let halves = line.components(separatedBy: " - ")
                        guard halves.count == 2 else { return false }
                        let left = halves[0].split(separator: " ")
                        let right = halves[1].split(separator: " ")
                        return left.count >= 6 && left[4] == Substring(home) && right.count >= 2
                            && right[0] == "tmpfs" && right[1] == Substring(source)
                    }
                    try #require(matching.count == 1)
                }
                let links = try await tool(elevated, ["/usr/sbin/ip", "-j", "link", "show"])
                let interfaces = try JSONDecoder().decode([Link].self, from: Data(links.utf8))
                try #require(interfaces.map(\.ifname) == ["lo"])
            }
            let regularBinary = try await file(binary, elevated: false)
            let rootBinary = try await file(binary)
            try #require(regularBinary == rootBinary)
            let runnerHash = try await cli.run(
                executable: "/usr/bin/sha256sum",
                arguments: ["--", binary],
                timeoutSeconds: 20,
                recording: .privateCommand
            )
            try AuthModesDirectCLI.requirePublic(
                Data(runnerHash.stdout.utf8),
                Data(runnerHash.stderr.utf8)
            )
            try runnerHash.requireSuccess()
            try #require(
                !runnerHash.timedOut && runnerHash.stderr.isEmpty
                    && runnerHash.stdout == regularBinary.sha256 + "  " + binary + "\n"
            )
            binaryHash = regularBinary.sha256
            for home in [descriptor.invokingHome, descriptor.rootHome] {
                if try await exists(home + "/.wendy") {
                    originalDirectories.insert(home + "/.wendy")
                }
            }
            let initial = try await inspect()
            try #require(initial.isEmpty)
            qualified = true
        }
        private struct Link: Decodable { let ifname: String }

        func inspect() async throws -> [String: File] {
            var files: [String: File] = [:]
            for directory in [descriptor.invokingHome + "/.wendy", descriptor.rootHome + "/.wendy"]
                + profiles
            {
                let link = try await execute(
                    descriptor.elevatedPrefix,
                    ["/usr/bin/test", "-L", directory]
                )
                try #require(
                    link.status.exitCode == 1 && link.stdout.isEmpty && link.stderr.isEmpty
                )
                if try await exists(directory) {
                    let kind = try await tool(
                        true,
                        ["/usr/bin/stat", "--printf=%f", "--", directory]
                    )
                    try #require(UInt32(kind, radix: 16).map { $0 & 0o170000 == 0o040000 } == true)
                    let listing = try await tool(
                        true,
                        [
                            "/usr/bin/find", directory, "-maxdepth", "1", "-mindepth", "1",
                            "-printf", "%f\t%y\n",
                        ]
                    )
                    for entry in listing.split(whereSeparator: \.isNewline) {
                        let fields = entry.split(separator: "\t", omittingEmptySubsequences: false)
                        try #require(
                            fields.count == 2
                                && ["config.json", "local-operator-key.pem"].contains(
                                    String(fields[0])
                                ) && fields[1] == "f"
                        )
                        let path = directory + "/" + fields[0]
                        files[path] = try await file(path)
                    }
                }
            }
            return files
        }

        private func snapshot(_ directory: URL) async throws -> [String: File] {
            var files: [String: File] = [:]
            for path in try FileManager.default.contentsOfDirectory(
                at: directory,
                includingPropertiesForKeys: nil
            ) {
                let a = try FileManager.default.attributesOfItem(atPath: path.path)
                try #require(
                    a[.type] as? FileAttributeType == .typeRegular
                        && (a[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid()
                )
                files[path.lastPathComponent] = try await file(path.path, elevated: false)
            }
            return files
        }

        /// Names are actual Go runtime receipts, never launcher PIDs. A missing
        /// counter keeps its matched readable receipt and still fails the test.
        static func captureNames(
            _ names: [String]
        ) throws -> (pid: Int32, selected: [String], complete: Bool) {
            let receipts = names.filter { $0.hasPrefix("invocation.") }
            guard receipts.count == 1 else { throw Failure.malformedCapture }
            let fields = receipts[0].split(separator: ".")
            guard fields.count == 3, let pid = Int32(fields[1]), pid > 0, Int64(fields[2]) != nil
            else { throw Failure.malformedCapture }
            let counters = names.filter { $0.hasPrefix("covcounters.") }
            var metadata: Set<String> = []
            for counter in counters {
                let parts = counter.split(separator: ".")
                guard parts.count == 4, parts[1].count == 32, parts[1].allSatisfy(\.isHexDigit),
                    Int32(parts[2]) == pid, let time = Int64(parts[3]),
                    time >= (Int64(fields[2]) ?? .max)
                else { throw Failure.malformedCapture }
                metadata.insert("covmeta." + parts[1])
            }
            let allowed = Set(receipts + counters).union(metadata)
            guard counters.isEmpty || Set(names) == allowed else { throw Failure.malformedCapture }
            return (pid, counters.isEmpty ? receipts : names.sorted(), !counters.isEmpty)
        }

        private func transfer(
            _ folder: URL,
            before: [String: File],
            directoryFD: Int32,
            originalDirectory: stat
        ) async throws -> (Int32, [String], [String], Bool) {
            let attributes = try FileManager.default.attributesOfItem(atPath: folder.path)
            try #require(
                attributes[.type] as? FileAttributeType == .typeDirectory
                    && (attributes[.posixPermissions] as? NSNumber)?.intValue == 0o700
                    && (attributes[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid()
            )
            let names = try FileManager.default.contentsOfDirectory(atPath: folder.path)
            let capture = try Self.captureNames(names)
            try #require(!FileManager.default.fileExists(atPath: "/proc/\(capture.pid)"))
            var directoryStat = stat()
            guard fstat(directoryFD, &directoryStat) == 0,
                directoryStat.st_dev == originalDirectory.st_dev,
                directoryStat.st_ino == originalDirectory.st_ino,
                UInt64(directoryStat.st_dev)
                    == (attributes[.systemNumber] as? NSNumber)?.uint64Value,
                UInt64(directoryStat.st_ino)
                    == (attributes[.systemFileNumber] as? NSNumber)?.uint64Value,
                directoryStat.st_uid == geteuid(), directoryStat.st_mode & 0o777 == 0o700
            else { throw Failure.changedFile }
            var imported: [String] = []
            var deduplicated: [String] = []
            for name in capture.selected {
                // Linux O_PATH pins even a root:0600 receipt without reading it.
                // O_NOFOLLOW + fstat reject links. Privileged core tools follow
                // this live descriptor, never the mutable staging pathname.
                let fd = openat(directoryFD, name, 0o10000000 | O_NOFOLLOW | O_CLOEXEC)
                guard fd >= 0 else { throw Failure.changedFile }
                defer { close(fd) }
                var prior = stat()
                guard fstat(fd, &prior) == 0, prior.st_mode & 0o170000 == 0o100000,
                    prior.st_uid == 0
                else { throw Failure.changedFile }
                if name.hasPrefix("invocation.") { try #require(prior.st_size == 0) }
                let object = "/proc/\(getpid())/fd/\(fd)"
                let originalHash = try await tool(true, ["/usr/bin/sha256sum", "--", object])
                _ = try await tool(
                    true,
                    [
                        "/usr/bin/chown", "--dereference", "--from=0", "\(geteuid()):\(getegid())",
                        "--", object,
                    ]
                )
                _ = try await tool(true, ["/usr/bin/chmod", "0600", "--", object])
                var after = stat()
                guard fstat(fd, &after) == 0, after.st_dev == prior.st_dev,
                    after.st_ino == prior.st_ino,
                    after.st_uid == geteuid(), after.st_gid == getegid(),
                    after.st_mode & 0o777 == 0o600,
                    after.st_size == prior.st_size
                else { throw Failure.changedFile }
                let readableHash = try await tool(false, ["/usr/bin/sha256sum", "--", object])
                try #require(readableHash == originalHash)
                let digest = String(originalHash.prefix(64))
                try #require(digest.count == 64 && digest.allSatisfy(\.isHexDigit))
                returnedFiles.append(
                    ReturnedFile(
                        name: name,
                        device: UInt64(prior.st_dev),
                        inode: UInt64(prior.st_ino),
                        size: UInt64(prior.st_size),
                        beforeUID: prior.st_uid,
                        afterUID: after.st_uid,
                        afterMode: after.st_mode & 0o777,
                        sha256: digest,
                        descriptorBound: true
                    )
                )
                let destination = try #require(native).appendingPathComponent(name)
                if FileManager.default.fileExists(atPath: destination.path) {
                    let old = try FileManager.default.attributesOfItem(atPath: destination.path)
                    try #require(
                        name.hasPrefix("covmeta.")
                            && old[.type] as? FileAttributeType == .typeRegular
                            && (old[.ownerAccountID] as? NSNumber)?.uint32Value == geteuid()
                    )
                    let equal =
                        try Data(contentsOf: destination)
                        == Data(contentsOf: URL(fileURLWithPath: object))
                    try #require(equal)
                    deduplicated.append(name)
                } else {
                    guard
                        linkat(AT_FDCWD, object, AT_FDCWD, destination.path, AT_SYMLINK_FOLLOW) == 0
                    else { throw Failure.changedFile }
                    imported.append(name)
                }
                var current = stat()
                guard fstatat(directoryFD, name, &current, AT_SYMLINK_NOFOLLOW) == 0,
                    current.st_dev == prior.st_dev, current.st_ino == prior.st_ino,
                    current.st_mode & 0o170000 == 0o100000,
                    unlinkat(directoryFD, name, 0) == 0
                else { throw Failure.changedFile }
            }
            let after = try await snapshot(try #require(native))
            try #require(
                before.allSatisfy { after[$0.key] == $0.value }
                    && Set(after.keys) == Set(before.keys).union(imported)
            )
            return (capture.pid, imported, deduplicated, capture.complete)
        }

        func call(
            _ arguments: [String],
            elevated: Bool,
            exit: Int,
            refusal: String? = nil,
            configDirectory: String? = nil
        ) async throws -> String {
            try #require(qualified)
            let prefix = elevated ? descriptor.elevatedPrefix : descriptor.ordinaryPrefix
            if let configDirectory { try #require(profiles.contains(configDirectory)) }
            let command =
                ["/usr/bin/env", "WENDY_ANALYTICS=false"]
                + (configDirectory.map { ["WENDY_CONFIG_DIR=" + $0] } ?? []) + [binary] + arguments
            returnedFiles = []
            let before: [String: File]?
            if let native { before = try await snapshot(native) } else { before = nil }
            var output: WendyE2EShellResult?
            var handed: (Int32, [String], [String], Bool)?
            var failure: (any Error)?
            if elevated, native != nil {
                let folder = artifacts.appendingPathComponent("sudo-native-" + UUID().uuidString)
                try FileManager.default.createDirectory(
                    at: folder,
                    withIntermediateDirectories: false,
                    attributes: [.posixPermissions: 0o700]
                )
                let directoryFD = open(folder.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
                guard directoryFD >= 0 else { throw Failure.changedFile }
                defer { close(directoryFD) }
                var originalDirectory = stat()
                guard fstat(directoryFD, &originalDirectory) == 0,
                    originalDirectory.st_uid == geteuid(),
                    originalDirectory.st_mode & 0o777 == 0o700,
                    try FileManager.default.contentsOfDirectory(atPath: folder.path).isEmpty
                else { throw Failure.changedFile }
                do {
                    output = try await execute(
                        prefix,
                        command,
                        cover: folder
                    )
                } catch { failure = error }
                do {
                    handed = try await transfer(
                        folder,
                        before: try #require(before),
                        directoryFD: directoryFD,
                        originalDirectory: originalDirectory
                    )
                } catch {
                    if failure == nil {
                        failure = error
                    } else {
                        Issue.record(error, "Interrupted sudo native handoff also failed")
                    }
                }
                if handed != nil { try FileManager.default.removeItem(at: folder) }
            } else {
                do {
                    output = try await execute(
                        prefix,
                        command
                    )
                    if let native, let before {
                        let after = try await snapshot(native)
                        let added = Array(Set(after.keys).subtracting(before.keys))
                        let current =
                            added.filter { !$0.hasPrefix("covmeta.") }
                            + after.keys.filter { $0.hasPrefix("covmeta.") }
                        let capture = try Self.captureNames(current)
                        try #require(
                            capture.complete
                                && !FileManager.default.fileExists(atPath: "/proc/\(capture.pid)")
                        )
                        handed = (capture.pid, [], [], true)
                    }
                } catch { failure = error }
            }
            observations.append(
                Invocation(
                    command: arguments,
                    elevated: elevated,
                    exit: output?.status.exitCode,
                    actualPID: handed?.0,
                    imported: handed?.1 ?? [],
                    deduplicatedMetadata: handed?.2 ?? [],
                    ordinaryUIDReadAndHashVerified: native == nil || handed != nil,
                    returnedFiles: returnedFiles
                )
            )
            if let failure { throw failure }
            if native != nil { try #require(handed?.3 == true) }
            let result = try #require(output)
            try #require(result.status.exitCode == exit)
            if let refusal {
                try #require((result.stdout + result.stderr).contains(refusal))
            } else {
                try #require(result.stderr.isEmpty)
            }
            return result.stdout + result.stderr
        }

        func createProfile() async throws -> String {
            try #require(qualified)
            let path = descriptor.invokingHome + "/auth-modes-a27-" + UUID().uuidString
            let present = try await exists(path)
            try #require(!present)
            _ = try await tool(false, ["/usr/bin/mkdir", "--mode=0700", "--", path])
            profiles.append(path)
            return path
        }

        func cleanup() async throws {
            guard qualified else { return }
            let files = try await inspect()
            for (path, expected) in files {
                let actual = try await file(path)
                try #require(actual == expected)
                _ = try await tool(true, ["/usr/bin/rm", "--", path])
            }
            for directory in [descriptor.invokingHome + "/.wendy", descriptor.rootHome + "/.wendy"]
                + profiles
            {
                if !originalDirectories.contains(directory), try await exists(directory) {
                    _ = try await tool(true, ["/usr/bin/rmdir", "--", directory])
                }
            }
            let remaining = try await inspect()
            try #require(remaining.isEmpty)
            struct Receipt: Encodable {
                let binarySHA256: String
                let commands: [Invocation]
                let privateHomeSourcesVerified, noIdentityOrConfigRemains: Bool
                let cleanedFiles: [String]
            }
            try JSONEncoder().encode(
                Receipt(
                    binarySHA256: binaryHash,
                    commands: observations,
                    privateHomeSourcesVerified: true,
                    noIdentityOrConfigRemains: true,
                    cleanedFiles: files.keys.sorted()
                )
            ).write(to: artifacts.appendingPathComponent("auth-modes-sudo-identity.json"))
        }
    }
#endif
