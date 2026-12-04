// Executed by the real CLI as the foreground postStart hook. Record the first
// observation before returning; the fast hook must stay alive until SIGINT.
import Foundation

#if os(Linux)
    import Glibc
#else
    import Darwin
#endif

struct Failure: Error, CustomStringConvertible {
    let description: String
    init(_ message: String) { description = message }
}

func command(_ args: [String]) throws -> String {
    let child = Process()
    child.executableURL = URL(fileURLWithPath: "/usr/bin/env")
    child.arguments = args
    let stdout = Pipe()
    child.standardOutput = stdout
    try child.run()
    let bytes = stdout.fileHandleForReading.readDataToEndOfFile()
    child.waitUntilExit()
    guard child.terminationReason == .exit, child.terminationStatus == 0,
        let result = String(data: bytes, encoding: .utf8)
    else {
        throw Failure("Hook observation failed: " + args[0])
    }
    return result
}

func run() throws {
    let args = CommandLine.arguments
    guard args.count == 6 else { throw Failure("Expected journal, label, app, service and port") }
    let label = args[2]
    var monotonic = timespec()
    guard clock_gettime(CLOCK_MONOTONIC, &monotonic) == 0 else { throw Failure("clock_gettime") }
    var row: [String: Any] = [
        "label": label, "app": args[3], "service": args[4], "pid": getpid(),
        "at": UInt64(monotonic.tv_sec) * 1_000_000_000 + UInt64(monotonic.tv_nsec),
    ]
    if label == "group" {
        #if os(Linux)
            var boot = timespec()
            let hz = sysconf(Int32(_SC_CLK_TCK))
            guard hz > 0, clock_gettime(CLOCK_BOOTTIME, &boot) == 0 else {
                throw Failure("boot ticks")
            }
            row["entryTicks"] = boot.tv_sec * hz + boot.tv_nsec * hz / 1_000_000_000
        #else
            throw Failure("Group task birth requires Linux")
        #endif
    }
    func append(_ phase: String) throws {
        row["phase"] = phase
        let handle = try FileHandle(forWritingTo: URL(fileURLWithPath: args[1]))
        defer { try? handle.close() }
        guard flock(handle.fileDescriptor, LOCK_EX) == 0 else { throw Failure("lock hook journal") }
        try handle.seekToEnd()
        var bytes = try JSONSerialization.data(withJSONObject: row, options: [.sortedKeys])
        bytes.append(10)
        try handle.write(contentsOf: bytes)
    }
    try append("entry")
    do {
        if label == "group" {
            let table = try command([
                "ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "tasks",
                "list",
            ])
            row["taskTable"] = table
            var births = [String: UInt64]()
            for line in table.split(separator: "\n").dropFirst() {
                let fields = line.split(whereSeparator: \.isWhitespace)
                guard fields.count == 3 else { throw Failure("Invalid ctr tasks row") }
                for role in ["fast", "slow"] where fields[0] == args[3] + "_" + role {
                    guard fields[2] == "RUNNING", births[role] == nil, let pid = Int(fields[1]),
                        pid > 1
                    else { throw Failure("Invalid service task") }
                    let stat = try String(contentsOfFile: "/proc/\(pid)/stat", encoding: .utf8)
                    guard let end = stat.lastIndex(of: ")") else {
                        throw Failure("Invalid task stat")
                    }
                    let parts = stat[stat.index(after: end)...].split(
                        whereSeparator: \.isWhitespace
                    )
                    guard parts.count > 19, let ticks = UInt64(parts[19]), ticks > 0 else {
                        throw Failure("Missing task birth time")
                    }
                    births[role] = ticks
                }
            }
            row["births"] = births
        } else {
            guard ["fast", "slow"].contains(label), let port = UInt16(args[5]), port > 0 else {
                throw Failure("Invalid hook scope")
            }
            let response = try command([
                "curl", "--silent", "--show-error", "--noproxy", "*", "--max-time", "3",
                "--write-out", "\n%{http_code}", "http://127.0.0.1:\(port)/ready",
            ])
            guard response.hasSuffix("\n200") else { throw Failure("Expected first HTTP 200") }
            row["http"] = try JSONSerialization.jsonObject(with: Data(response.dropLast(4).utf8))
        }
        try append("observed")
    } catch {
        row["error"] = String(describing: error)
        try append("error")
        throw error
    }
    if label == "fast" { while true { _ = pause() } }
}

do { try run() } catch {
    FileHandle.standardError.write(Data("\(error)\n".utf8))
    exit(1)
}
