#if os(Linux)
    import ArgumentParser
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CoreFoundation
    import Foundation
    import Glibc

    /// Process evidence from the CLI host. Descriptor names and environment bytes stay local.
    struct ManagedAgentIdentity {
        let pid: Int32
        let config: URL
        private let openTargets: Set<String>

        init(run: String, binaries: String) throws {
            let managed = URL(fileURLWithPath: run).resolvingSymlinksInPath()
                .appendingPathComponent("managed-agent")
            guard
                let process = Int32(
                    try Self.text(managed.appendingPathComponent("pid").path)
                        .trimmingCharacters(in: .whitespacesAndNewlines)
                ), process > 1
            else { throw ValidationError("Invalid managed Agent PID") }
            let proc = "/proc/\(process)"
            let config = managed.appendingPathComponent("config")
            guard try ManagedAgentRuntime.sameFile(proc + "/exe", binaries + "/wendy-agent") else {
                throw ValidationError("Unexpected Agent executable")
            }
            let env = try Self.bytes(proc + "/environ").split(separator: 0)
            guard env.contains(Data(("WENDY_CONFIG_PATH=" + config.path).utf8)) else {
                throw ValidationError("Agent does not own this run's config")
            }
            guard env.contains(Data("WENDY_AGENT_PORT=50051".utf8)) else {
                throw ValidationError("Wrong managed Agent port")
            }
            let launcher = try Self.parent(of: process)
            var ancestor = getpid()
            while ancestor > 1 && ancestor != launcher { ancestor = try Self.parent(of: ancestor) }
            guard ancestor == launcher, launcher > 1 else {
                throw ValidationError("Agent and scenario do not share a launcher")
            }
            let args = try Self.bytes("/proc/\(launcher)/cmdline").split(separator: 0)
            guard
                args.contains(where: {
                    $0.split(separator: UInt8(ascii: "/")).last.map {
                        $0.elementsEqual("E2ETest.sh".utf8)
                    } == true
                })
            else { throw ValidationError("Unexpected managed Agent launcher") }

            let fdDir = proc + "/fd/"
            let targets = try Set(
                FileManager.default.contentsOfDirectory(atPath: fdDir).compactMap { fd -> String? in
                    do {
                        return try FileManager.default.destinationOfSymbolicLink(atPath: fdDir + fd)
                    } catch {
                        // The running Agent can close an FD between listing and reading the link.
                        var info = stat()
                        if fstatat(AT_FDCWD, fdDir + fd, &info, AT_SYMLINK_NOFOLLOW) != 0
                            && errno == ENOENT
                        {
                            return nil
                        }
                        throw error
                    }
                }
            )
            var listeners = Set<String>()
            for table in ["/proc/net/tcp", "/proc/net/tcp6"] {
                var info = stat()
                if fstatat(AT_FDCWD, table, &info, 0) != 0 && errno == ENOENT { continue }
                for row in try Self.text(table).split(separator: "\n").dropFirst() {
                    let fields = row.split(whereSeparator: \.isWhitespace)
                    guard fields.count > 9, let portField = fields[1].split(separator: ":").last,
                        let port = UInt16(portField, radix: 16)
                    else { throw ValidationError("Invalid Linux TCP listener table") }
                    if port == 50051 && fields[3] == "0A" {
                        listeners.insert("socket:[\(fields[9])]")
                    }
                }
            }
            guard !listeners.isEmpty, listeners.isSubset(of: targets) else {
                throw ValidationError("Managed Agent listener ownership mismatch")
            }
            guard try ManagedAgentRuntime.sameFile("/proc/self/ns/mnt", proc + "/ns/mnt") else {
                throw ValidationError("Unexpected Agent mount namespace")
            }
            self.pid = process
            self.config = config
            self.openTargets = targets
        }

        func ownsAll(_ targets: Set<String>) -> Bool {
            !targets.isEmpty && targets.isSubset(of: openTargets)
        }

        func requireLogStore() throws {
            let store = config.appendingPathComponent("state/telemetry")
            for name in try FileManager.default.contentsOfDirectory(atPath: store.path)
            where name.hasPrefix("logs-") && name.hasSuffix(".bin") {
                let path = store.appendingPathComponent(name).path
                var file = stat()
                if openTargets.contains(path), fstatat(AT_FDCWD, path, &file, 0) == 0,
                    (file.st_mode & mode_t(Glibc.S_IFMT)) == mode_t(Glibc.S_IFREG), file.st_size > 0
                {
                    print("Managed Agent \(pid) has written \(name) in its private telemetry store")
                    return
                }
            }
            throw ValidationError("Agent has no open, nonempty private log segment")
        }

        private static func parent(of pid: Int32) throws -> Int32 {
            let line = try text("/proc/\(pid)/stat")
            guard let end = line.lastIndex(of: ")") else {
                throw ValidationError("Invalid process stat")
            }
            let fields = line[line.index(after: end)...].split(whereSeparator: \.isWhitespace)
            guard fields.count >= 2, let parent = Int32(fields[1]) else {
                throw ValidationError("Invalid parent PID")
            }
            return parent
        }

        private static func bytes(_ path: String) throws -> Data {
            let handle = try FileHandle(forReadingFrom: URL(fileURLWithPath: path))
            defer { try? handle.close() }
            return try handle.readToEnd() ?? Data()
        }

        private static func text(_ path: String) throws -> String {
            guard let value = String(data: try bytes(path), encoding: .utf8) else {
                throw ValidationError("Invalid text in a managed Agent observation")
            }
            return value
        }
    }
#endif
