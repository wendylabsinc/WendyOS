import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    import Glibc
    import CoreFoundation
    #if canImport(CDispatch)
        import CDispatch
    #endif
#endif

struct ROS2ServiceProcesses {
    struct Lifetime: Equatable, Codable {
        let pid: Int
        let startTicks: UInt64
    }

    struct FileID: Equatable, Codable {
        let device, inode: UInt64
    }

    struct Namespaces: Codable {
        let network, ipc: FileID
        let sharedMemory: FileID?
    }

    struct Invalid: Error, CustomStringConvertible {
        let description: String
        init(_ text: String) { description = text }
    }

    static func checkLifetimes(_ before: [String: Lifetime], _ after: [String: Lifetime], inspected: [String: Int]) throws {
        guard Set(after.keys) == ["talker", "listener"], Set(inspected.values).count == 2,
            before == after, after.mapValues(\.pid) == inspected
        else { throw Invalid("ROS services changed during inspection or shared a process") }
    }

    static func checkNamespaces(_ talker: Namespaces, _ listener: Namespaces, deviceNetwork: FileID?) throws {
        if let deviceNetwork {
            guard talker.network == deviceNetwork, listener.network == deviceNetwork else {
                throw Invalid("Both services must use the private device network")
            }
            guard talker.ipc != listener.ipc else { throw Invalid("Unexpected shared IPC") }
        } else {
            guard talker.network == listener.network else { throw Invalid("unshared ns/net") }
            guard talker.ipc == listener.ipc else { throw Invalid("unshared ns/ipc") }
            guard let sharedMemory = talker.sharedMemory, sharedMemory == listener.sharedMemory else {
                throw Invalid("unshared root/dev/shm")
            }
        }
    }

    #if os(Linux)
        static func runningPID(_ task: String, in table: String) throws -> Int32 {
            let rows = table.split(whereSeparator: \.isNewline).map {
                $0.split(whereSeparator: \.isWhitespace)
            }
            try #require(rows.first == ["TASK", "PID", "STATUS"])
            let matches = rows.dropFirst().filter { $0.first == Substring(task) }
            let row = try #require(matches.count == 1 ? matches.first : nil)
            try #require(row.count == 3 && row[2] == "RUNNING")
            let pid = try #require(Int32(row[1]))
            try #require(pid > 1)
            return pid
        }

        static func lifetimes(_ cli: WendyE2ESession, app: String) async throws -> [String: Lifetime] {
            let listing = try await cli.run(
                executable: "/usr/bin/env",
                arguments: ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default", "tasks", "ls"],
                timeoutSeconds: 10, requireUTF8: true
            )
            try listing.requireSuccess()
            let pids = try HTTPAppFixture.managedServicePIDs(listing.stdout, app: app, roles: ["talker", "listener"])
            return try pids.mapValues { Lifetime(pid: $0, startTicks: try HTTPAppFixture.taskStartTicks($0)) }
        }

        static func verify(
            _ cli: WendyE2ESession, app: String, deviceBus: Bool, before: [String: Lifetime], inspected: [String: Int]
        ) async throws {
            func identity(_ path: String) throws -> FileID {
                let stat = try MediaEpisodeFixture.status(path)
                return FileID(device: UInt64(stat.st_dev), inode: UInt64(stat.st_ino))
            }
            func namespaces(_ pid: Int) throws -> Namespaces {
                let root = "/proc/\(pid)/"
                return try Namespaces(
                    network: identity(root + "ns/net"), ipc: identity(root + "ns/ipc"),
                    sharedMemory: deviceBus ? nil : identity(root + "root/dev/shm")
                )
            }
            guard let publisher = before["talker"], let subscriber = before["listener"] else {
                throw Invalid("Expected both ROS services")
            }
            let talker = try namespaces(publisher.pid)
            let listener = try namespaces(subscriber.pid)
            let network = deviceBus ? try identity("/proc/self/ns/net") : nil
            let after = try await lifetimes(cli, app: app)
            try checkLifetimes(before, after, inspected: inspected)
            struct Receipt: Codable {
                let processes: [String: Lifetime]
                let talker, listener: Namespaces
                let deviceNetwork: FileID?
            }
            if let directory = cli.recorder?.testDirectoryPath {
                let file = URL(fileURLWithPath: directory).appendingPathComponent("ros-service-processes.json")
                try JSONEncoder().encode(Receipt(processes: after, talker: talker, listener: listener, deviceNetwork: network))
                    .write(to: file, options: .withoutOverwriting)
            }
            try checkNamespaces(talker, listener, deviceNetwork: network)
        }
    #endif
}
