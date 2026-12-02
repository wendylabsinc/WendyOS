#if os(Linux)
    import Foundation
    import Testing
    import WendyE2ETesting
    import Glibc

    extension MediaEpisodeFixture {
        struct ProcessIdentity: Hashable {
            let pid: Int32
            let birth: Int64
            var receipt: [Int64] { [Int64(pid), birth] }
        }

        static func processFields(_ pid: Int32) throws -> [Substring] {
            let raw = try text("/proc/\(pid)/stat")
            let close = try #require(raw.lastIndex(of: ")"))
            let fields = raw[raw.index(after: close)...].split(separator: " ")
            try mediaRequire(fields.count > 19, "Short process stat for \(pid)")
            return fields
        }
        static func identity(_ pid: Int32) throws -> ProcessIdentity {
            let fields = try processFields(pid)
            return ProcessIdentity(pid: pid, birth: try #require(Int64(fields[19])))
        }
        static func parent(_ pid: Int32) throws -> Int32 {
            try #require(Int32(try processFields(pid)[1]))
        }
        static func descends(_ start: Int32, from ancestor: Int32) throws -> Bool {
            var seen = Set<Int32>()
            var pid = start
            while pid > 1 && pid != ancestor {
                try mediaRequire(seen.insert(pid).inserted, "Process ancestry changed")
                pid = try parent(pid)
            }
            return ancestor > 1 && pid == ancestor
        }

        static func args(_ path: String) throws -> [String] {
            try Data(contentsOf: URL(fileURLWithPath: path)).split(separator: 0).map {
                String(decoding: $0, as: UTF8.self)
            }
        }
        static func status(_ path: String, follow: Bool = true) throws -> stat {
            var value = stat()
            guard (follow ? stat(path, &value) : lstat(path, &value)) == 0 else {
                throw POSIXError(.init(rawValue: errno) ?? .EIO)
            }
            return value
        }
        static func sameFile(_ a: String, _ b: String) throws -> Bool {
            let x = try status(a)
            let y = try status(b)
            return x.st_dev == y.st_dev && x.st_ino == y.st_ino
        }
        static func missing(_ err: any Error) -> Bool {
            let e = err as NSError
            if e.domain == NSPOSIXErrorDomain { return [Int(ENOENT), Int(ESRCH)].contains(e.code) }
            if e.domain == NSCocoaErrorDomain
                && [NSFileNoSuchFileError, NSFileReadNoSuchFileError].contains(e.code)
            {
                return true
            }
            return (e.userInfo[NSUnderlyingErrorKey] as? NSError).map { missing($0) } ?? false
        }
        static func children(_ path: String) throws -> [String] {
            try FileManager.default.contentsOfDirectory(atPath: path).map { path + "/" + $0 }
        }
        static func requireManagedAgent(_ pid: Int32, run: String, executable: String) throws {
            let proc = "/proc/\(pid)"
            let env = try args(proc + "/environ")
            let config = run + "/managed-agent/config"
            let store = config + "/episodes"
            try mediaRequire(
                sameFile(proc + "/exe", executable)
                    && sameFile("/proc/self/ns/mnt", proc + "/ns/mnt")
                    && URL(fileURLWithPath: store).resolvingSymlinksInPath().path == store
                    && env.contains("WENDY_CONFIG_PATH=" + config)
                    && env.contains("WENDY_DATA_DIR=" + store)
                    && env.contains("WENDY_AGENT_PORT=50051"),
                "Foreign Agent process or store"
            )
            let launcher = try parent(pid)
            try mediaRequire(
                descends(getpid(), from: launcher)
                    && args("/proc/\(launcher)/cmdline").contains {
                        URL(fileURLWithPath: $0).lastPathComponent == "E2ETest.sh"
                    },
                "Foreign test launcher"
            )
            var sockets = Set<String>()
            for file in try children(proc + "/fd") {
                do {
                    sockets.insert(try FileManager.default.destinationOfSymbolicLink(atPath: file))
                } catch  where missing(error) {}
            }
            var primary = false
            for table in ["/proc/net/tcp", "/proc/net/tcp6"] {
                guard FileManager.default.fileExists(atPath: table) else { continue }
                for row in try text(table).split(separator: "\n").dropFirst() {
                    let f = row.split(whereSeparator: \.isWhitespace)
                    try mediaRequire(f.count >= 10, "Malformed TCP row")
                    let port = UInt16(f[1].split(separator: ":").last ?? "", radix: 16)
                    if f[3] == "0A" && (port == 50051 || port == 50052) {
                        try mediaRequire(
                            sockets.contains("socket:[\(f[9])]"),
                            "Foreign listener on port \(port ?? 0)"
                        )
                        primary = primary || port == 50051
                    }
                }
            }
            try mediaRequire(primary, "Missing Agent listener")
        }
        static func nodeStat() throws -> stat {
            let s = try status("/dev/video63", follow: false)
            try mediaRequire(s.st_mode & S_IFMT == S_IFCHR, "Unexpected camera node type")
            return s
        }
        static func holders() throws -> Set<ProcessIdentity> {
            let device = try nodeStat().st_rdev
            var found = Set<ProcessIdentity>()
            for pid in try FileManager.default.contentsOfDirectory(atPath: "/proc").compactMap(
                Int32.init
            ) {
                do {
                    let before = try identity(pid)
                    for thread in try children("/proc/\(pid)/task") {
                        do {
                            for fd in try children(thread + "/fd") {
                                do {
                                    let value = try status(fd)
                                    if value.st_mode & S_IFMT == S_IFCHR && value.st_rdev == device
                                    {
                                        try mediaRequire(
                                            identity(pid) == before,
                                            "Camera holder changed identity"
                                        )
                                        found.insert(before)
                                    }
                                } catch  where missing(error) {}
                            }
                        } catch  where missing(error) {}
                    }
                } catch  where missing(error) {}
            }
            return found
        }

        func onlyHolders(
            _ expected: Set<ProcessIdentity>,
            releasing: Set<ProcessIdentity> = []
        ) async throws {
            let deadline = ContinuousClock.now + .seconds(7)
            repeat {
                let actual = try Self.holders()
                try mediaRequire(
                    expected.isSubset(of: actual) && actual.isSubset(of: expected.union(releasing)),
                    "Unexpected camera holders \(actual), expected \(expected)"
                )
                if actual == expected {
                    try event(["holders": actual.sorted { $0.pid < $1.pid }.map(\.receipt)])
                    return
                }
                try await Task.sleep(for: .milliseconds(100))
            } while ContinuousClock.now < deadline
            throw MediaEvidenceError("Producer failed to release its capture descriptor")
        }

        func producer(_ cli: WendyE2ESession, owner: MediaJSON) async throws -> ProcessIdentity {
            // Use the reserved fixture's read-only native pipeline and descriptor observation.
            let module = Self.packet.appendingPathComponent("observe-capture.py")
            let result = try await run(
                cli,
                "/usr/bin/python3",
                [
                    "-BI", "-c",
                    "import json,runpy,sys; print(json.dumps(runpy.run_path(sys.argv[1])['producer_identity'](int(sys.argv[2]))))",
                    module.path, String(try owner["agent"].int),
                ]
            )
            let pair = try JSONDecoder().decode([String].self, from: Data(result.utf8))
            try mediaRequire(pair.count == 2, "Invalid native producer identity")
            return ProcessIdentity(
                pid: try #require(Int32(pair[0])),
                birth: try #require(Int64(pair[1]))
            )
        }

        func workers(owner: MediaJSON) throws -> [ProcessIdentity] {
            let project = try MediaJSON.read(work.appendingPathComponent("project.json")).text
            let agent = try Int32(owner["agent"].int)
            var workers: [ProcessIdentity] = []
            for pid in try FileManager.default.contentsOfDirectory(atPath: "/proc").compactMap(
                Int32.init
            ) {
                do {
                    let before = try Self.identity(pid)
                    let cmd = try Self.args("/proc/\(pid)/cmdline")
                    guard cmd.suffix(2).elementsEqual(["-u", project + "/worker.py"]),
                        try Self.sameFile("/proc/\(pid)/exe", project + "/.venv/bin/python")
                    else { continue }
                    try mediaRequire(
                        Self.descends(pid, from: agent) && Self.identity(pid) == before,
                        "Foreign detector worker"
                    )
                    workers.append(before)
                } catch  where Self.missing(error) {}
            }
            return workers
        }
        func requireWorkerExited(_ worker: ProcessIdentity, owner: MediaJSON) throws {
            try mediaRequire(workers(owner: owner).isEmpty, "A detector worker is still running")
            do {
                try mediaRequire(
                    Self.identity(worker.pid) != worker,
                    "The original detector survived"
                )
            } catch  where Self.missing(error) {}
        }
        func memory(_ worker: ProcessIdentity, producer: ProcessIdentity) throws {
            var values: [String: String] = [:]
            for line in try Self.text("/proc/\(worker.pid)/status").split(separator: "\n") {
                let f = line.split(separator: ":", maxSplits: 1)
                if let key = f.first, ["VmRSS", "VmHWM"].contains(String(key)), f.count == 2 {
                    values[String(key)] = f[1].trimmingCharacters(in: .whitespaces)
                }
            }
            try mediaRequire(
                values.count == 2 && Self.identity(worker.pid) == worker,
                "Detector changed during memory observation"
            )
            try event([
                "worker": worker.receipt, "producer": producer.receipt.map(String.init),
                "memory": values, "bootNanos": try Self.bootNanos(),
            ])
        }
        static func bootNanos() throws -> Int64 {
            #if os(Linux)
                var t = timespec()
                guard clock_gettime(CLOCK_BOOTTIME, &t) == 0 else { throw POSIXError(.EIO) }
                return Int64(t.tv_sec) * 1_000_000_000 + Int64(t.tv_nsec)
            #else
                throw MediaEvidenceError("CLOCK_BOOTTIME requires the reserved Linux guest")
            #endif
        }
    }

#endif
