import ArgumentParser
import Foundation

#if os(Linux)
    import Glibc
#endif

struct ManagedAgentCommand: ParsableCommand {
    static let configuration = CommandConfiguration(
        commandName: "managed-agent",
        abstract: "Verify the isolated Linux runtime and the running managed Agent.",
        subcommands: [
            Preflight.self, NetworkPreflight.self, Verify.self, Simulator.self, Runtime.self,
        ]
    )

    struct Runtime: ParsableCommand {
        static let configuration = CommandConfiguration(
            abstract: "Verify the private Linux mounts and containerd socket peer."
        )

        func run() throws {
            #if os(Linux)
                try ManagedAgentRuntime.requirePrivateContainerd()
            #else
                throw ValidationError("Managed runtime verification requires Linux")
            #endif
        }
    }

    struct Verify: ParsableCommand {
        @Argument var runDirectory: String
        @Argument var binaryDirectory: String

        func run() throws {
            #if os(Linux)
                try ManagedAgentRuntime.requirePrivateContainerd()
                try ManagedAgentIdentity(run: runDirectory, binaries: binaryDirectory)
                    .requireLogStore()
            #else
                throw ValidationError("Managed Agent verification requires Linux")
            #endif
        }
    }

    struct Simulator: ParsableCommand {
        @Argument var runDirectory: String
        @Argument var expectedPID: String

        func run() throws {
            #if os(Linux)
                let agent = try ManagedAgentIdentity(
                    run: runDirectory,
                    binaries: runDirectory + "/coverage/bin"
                )
                guard String(agent.pid) == expectedPID else {
                    throw ValidationError("Wrong simulator wrapper Agent PID")
                }
                print("Verified simulator wrapper Agent \(agent.pid) at 127.0.0.1:50051")
            #else
                throw ValidationError("Simulator Agent verification requires Linux")
            #endif
        }
    }

    struct Preflight: ParsableCommand {
        mutating func run() throws {
            #if os(Linux)
                try ManagedAgentRuntime.preflight()
            #else
                throw ValidationError("Managed Agent preflight requires Linux")
            #endif
        }
    }

    struct NetworkPreflight: ParsableCommand {
        static let configuration = CommandConfiguration(
            commandName: "network-preflight",
            abstract: "Verify the isolated Linux app-network runtime."
        )

        @Option(name: .long, help: "Managed E2E run directory to verify.")
        var runDirectory: String?

        @Option(name: .long, help: "Managed Agent binary directory to verify.")
        var binaryDirectory: String?

        @Option(name: .long, help: "Pinned image reference expected in private containerd.")
        var image: String?

        func run() throws {
            #if os(Linux)
                switch (runDirectory, binaryDirectory, image) {
                case (nil, nil, nil):
                    // Keep the suite's existing host preflight invocation stable.
                    try ManagedAgentRuntime.networkPreflight()
                case (let run?, let binaries?, let image?):
                    try ManagedAgentRuntime.networkFixturePreflight(
                        run: run,
                        binaries: binaries,
                        image: image
                    )
                default:
                    throw ValidationError(
                        "Run directory, binary directory and image must be provided together"
                    )
                }
            #else
                throw ValidationError("Managed app-network preflight requires Linux")
            #endif
        }
    }
}

#if os(Linux)
    enum ManagedAgentRuntime {
        static func requirePrivateContainerd() throws {
            let mountNamespace = "/proc/self/ns/mnt"
            guard try !sameFile(mountNamespace, "/proc/1/ns/mnt") else {
                throw ValidationError("Managed Agent requires a private mount namespace")
            }
            for path in ["/run", "/var", "/etc"] {
                guard try !sameFile(path, "/proc/1/root" + path) else {
                    throw ValidationError("Managed Agent has shared " + path)
                }
            }

            let peer = try containerdPeer()
            guard try sameFile(mountNamespace, "/proc/\(peer)/ns/mnt") else {
                throw ValidationError("containerd belongs to a different mount namespace")
            }

        }

        static func preflight() throws {
            try requirePrivateContainerd()
            let fd = try streamSocket(AF_INET)
            defer { _ = close(fd) }
            var loopback = sockaddr_in()
            loopback.sin_family = sa_family_t(AF_INET)
            loopback.sin_port = UInt16(50051).bigEndian
            loopback.sin_addr.s_addr = in_addr_t(INADDR_LOOPBACK).bigEndian
            let result = withUnsafePointer(to: &loopback) { pointer in
                pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            guard result == 0 else { throw systemError("bind 127.0.0.1:50051") }
        }

        static func networkPreflight() throws {
            try requireNetworkRuntime(loopbackOnly: true)
        }

        private static func requireNetworkRuntime(loopbackOnly: Bool) throws {
            try requirePrivateContainerd()
            let currentPID = getpid()
            let containerd = try containerdPeer()
            for kind in ["mnt", "pid", "net"] {
                let guest = "/proc/1/root/proc/1/ns/\(kind)"
                guard try !sameFile("/proc/self/ns/\(kind)", guest) else {
                    throw ValidationError("Managed app network shares the guest \(kind) namespace")
                }
                guard
                    try sameFile(
                        "/proc/\(containerd)/ns/\(kind)",
                        "/proc/\(currentPID)/ns/\(kind)"
                    )
                else {
                    throw ValidationError(
                        "Managed app network containerd is outside the private \(kind) namespace"
                    )
                }
            }

            if loopbackOnly {
                let links = try commandOutput(["ip", "-j", "link"])
                guard
                    let rows = try JSONSerialization.jsonObject(with: Data(links.utf8))
                        as? [[String: Any]],
                    rows.count == 1,
                    rows[0]["ifname"] as? String == "lo",
                    (rows[0]["flags"] as? [String])?.contains("UP") == true
                else {
                    throw ValidationError("Managed app network must start with owned loopback only")
                }
            }

            let propagation = try commandOutput(["findmnt", "-n", "-o", "PROPAGATION", "-T", "/"])
                .trimmingCharacters(in: .whitespacesAndNewlines)
            guard propagation == "private" else {
                throw ValidationError("Managed app network requires private mount propagation")
            }
        }

        static func networkFixturePreflight(run: String, binaries: String, image: String) throws {
            try requireNetworkRuntime(loopbackOnly: false)

            let agent = try ManagedAgentIdentity(run: run, binaries: binaries)
            let containerd = try containerdPeer()
            let processName = try String(
                contentsOfFile: "/proc/\(containerd)/comm",
                encoding: .utf8
            ).trimmingCharacters(in: .whitespacesAndNewlines)
            guard processName == "containerd" else {
                throw ValidationError("Unexpected private containerd socket peer")
            }
            for kind in ["mnt", "pid", "net"] {
                guard try sameFile("/proc/self/ns/\(kind)", "/proc/\(agent.pid)/ns/\(kind)") else {
                    throw ValidationError("Managed Agent is outside the private \(kind) namespace")
                }
                guard try sameFile("/proc/self/ns/\(kind)", "/proc/\(containerd)/ns/\(kind)") else {
                    throw ValidationError("containerd is outside the private \(kind) namespace")
                }
            }

            try requireEmptyContainerInventory()
            try requireAvailablePort(18080)
            try requireAvailablePort(8080)
            try requireLoadedImage(image)
        }

        private static func requireEmptyContainerInventory() throws {
            let ctr = [
                "ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "default",
            ]
            let tasks = try commandOutput(ctr + ["tasks", "ls"])
            let taskRows = tasks.split(whereSeparator: \.isNewline)
            guard
                taskRows.first?.split(whereSeparator: \.isWhitespace).map(String.init)
                    == ["TASK", "PID", "STATUS"]
            else { throw ValidationError("Unknown private containerd task inventory") }
            guard taskRows.count == 1 else {
                throw ValidationError("Requires an empty private containerd task inventory")
            }

            let containers = try commandOutput(ctr + ["containers", "ls", "-q"])
            let containerRows =
                containers.isEmpty ? [] : containers.components(separatedBy: .newlines)
            guard containerRows.isEmpty else {
                throw ValidationError("Requires an empty private containerd container inventory")
            }
        }

        private static func requireAvailablePort(_ port: UInt16) throws {
            let fd = try streamSocket(AF_INET)
            defer { _ = close(fd) }
            var reuse: Int32 = 1
            guard
                setsockopt(
                    fd,
                    SOL_SOCKET,
                    SO_REUSEADDR,
                    &reuse,
                    socklen_t(MemoryLayout<Int32>.size)
                ) == 0
            else {
                throw systemError("set SO_REUSEADDR for port \(port)")
            }
            var address = sockaddr_in()
            address.sin_family = sa_family_t(AF_INET)
            address.sin_port = port.bigEndian
            address.sin_addr.s_addr = in_addr_t(INADDR_ANY).bigEndian
            let result = withUnsafePointer(to: &address) { pointer in
                pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    bind(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size))
                }
            }
            guard result == 0 else { throw systemError("bind 0.0.0.0:\(port)") }
        }

        private static func requireLoadedImage(_ image: String) throws {
            guard let digest = image.split(separator: "@", maxSplits: 1).last.map(String.init),
                digest.hasPrefix("sha256:")
            else { throw ValidationError("Expected a digest-pinned image reference") }
            let ctr = [
                "ctr", "--address", "/run/containerd/containerd.sock", "--namespace", "default",
            ]
            let output = try commandOutput(ctr + ["images", "ls"])
            let rows = output.split(whereSeparator: \.isNewline).dropFirst()
            guard
                rows.contains(where: { row in
                    let columns = row.split(whereSeparator: \.isWhitespace)
                    return columns.count > 2 && columns[0] == Substring(image)
                        && columns[2] == Substring(digest)
                })
            else {
                throw ValidationError("Pinned image must already be loaded into private containerd")
            }
        }

        private static func commandOutput(_ arguments: [String]) throws -> String {
            let process = Process()
            let stdout = Pipe()
            let stderr = Pipe()
            process.executableURL = URL(fileURLWithPath: "/usr/bin/timeout")
            process.arguments = ["10s"] + arguments
            process.standardInput = FileHandle.nullDevice
            process.standardOutput = stdout
            process.standardError = stderr
            do {
                try process.run()
                process.waitUntilExit()
            } catch {
                throw ValidationError("Could not run \(arguments.first ?? "command"): \(error)")
            }
            let output = stdout.fileHandleForReading.readDataToEndOfFile()
            let diagnostic = stderr.fileHandleForReading.readDataToEndOfFile()
            guard process.terminationStatus == 0 else {
                let message = String(decoding: diagnostic, as: UTF8.self)
                    .trimmingCharacters(in: .whitespacesAndNewlines)
                throw ValidationError(
                    "\(arguments.first ?? "Command") exited \(process.terminationStatus): \(message)"
                )
            }
            guard let text = String(data: output, encoding: .utf8) else {
                throw ValidationError("\(arguments.first ?? "Command") returned non-UTF-8 output")
            }
            return text.trimmingCharacters(in: .whitespacesAndNewlines)
        }

        static func sameFile(_ first: String, _ second: String) throws -> Bool {
            func identity(_ path: String) throws -> stat {
                var value = stat()
                guard fstatat(AT_FDCWD, path, &value, 0) == 0 else {
                    throw systemError("stat " + path)
                }
                return value
            }
            let a = try identity(first)
            let b = try identity(second)
            return a.st_dev == b.st_dev && a.st_ino == b.st_ino
        }

        private static func streamSocket(_ family: Int32) throws -> Int32 {
            let fd = socket(family, Int32(SOCK_STREAM.rawValue | SOCK_CLOEXEC.rawValue), 0)
            guard fd >= 0 else { throw systemError("socket") }
            return fd
        }

        private static func containerdPeer() throws -> Int32 {
            let fd = try streamSocket(AF_UNIX)
            defer { _ = close(fd) }
            var address = sockaddr_un()
            address.sun_family = sa_family_t(AF_UNIX)
            withUnsafeMutableBytes(of: &address.sun_path) {
                $0.copyBytes(from: "/run/containerd/containerd.sock".utf8)
            }
            let connected = withUnsafePointer(to: &address) { pointer in
                pointer.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                    connect(fd, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
                }
            }
            guard connected == 0 else { throw systemError("connect private containerd socket") }
            // Linux struct ucred consists of a signed PID and two 32-bit user/group IDs.
            var credentials = [Int32](repeating: 0, count: 3)
            let expected = socklen_t(credentials.count * MemoryLayout<Int32>.size)
            var length = expected
            let result = credentials.withUnsafeMutableBytes {
                getsockopt(fd, SOL_SOCKET, SO_PEERCRED, $0.baseAddress, &length)
            }
            guard result == 0 else { throw systemError("get containerd peer credentials") }
            guard length == expected && credentials[0] > 0 else {
                throw ValidationError("Missing containerd peer PID")
            }
            return credentials[0]
        }

        private static func systemError(_ operation: String) -> ValidationError {
            ValidationError("Managed Agent \(operation): " + String(cString: strerror(errno)))
        }
    }
#endif
