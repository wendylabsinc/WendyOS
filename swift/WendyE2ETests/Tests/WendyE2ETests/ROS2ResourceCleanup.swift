import Foundation
import WendyE2ETesting
#if os(Linux)
    import Glibc
#endif

/// Every destructive command is preceded by its exact-ID inventory or ownership check.
enum ROS2ResourceCleanup {
    static func checkOwner(_ labels: [String: String], name: String, app: String) throws {
        let owned: Bool
        if name == ROS2HostRuntime.sidecar {
            owned = [app + "_talker", app + "_listener"].contains(labels["sh.wendy/ros2.anchor.id"] ?? "")
                && labels["sh.wendy/ros2.sidecar"] == "humble"
        } else if name == app + "-observer" {
            owned = labels["e2e.observer"] == app
        } else {
            owned = labels["sh.wendy/app.id"] == app && name == app + "_" + (labels["sh.wendy/service"] ?? "")
        }
        guard owned else { throw ROS2ServiceProcesses.Invalid("Foreign ROS resource " + name) }
    }

    static func checkRestored(before: ROS2ResourceInventory, final: ROS2ResourceInventory, failures: [String]) throws {
        guard failures.isEmpty, final == before else {
            throw ROS2ServiceProcesses.Invalid("ROS cleanup failures \(failures); expected \(before), got \(final)")
        }
    }

    static func checkSharedMemory(remaining: [String], app: String) throws {
        guard !remaining.contains(app + "_listener"), !remaining.contains(app + "_talker") else {
            throw ROS2ServiceProcesses.Invalid("App still holds shared memory")
        }
    }

    static func perform(
        app: String,
        command: ([String]) async throws -> String,
        removeSharedMemory: () async throws -> Void
    ) async -> [String] {
        let ctr = ROS2ServiceInspection.ctr
        let docker = ROS2HostRuntime.docker
        var failures: [String] = []
        func attempt(_ body: () async throws -> Void) async {
            do { try await body() } catch { failures.append(String(describing: error)) }
        }
        func remove(_ name: String, list: [String], delete: [String]) async throws {
            let rows = try await command(list).split(whereSeparator: \.isNewline)
            if rows.contains(Substring(name)) { _ = try await command(delete + [name]) }
        }
        for name in [app + "-observer", ROS2HostRuntime.sidecar, app + "_listener", app + "_talker"] {
            await attempt {
                let names = try await command(ctr + ["containers", "ls", "-q"]).split(whereSeparator: \.isNewline)
                guard names.contains(Substring(name)) else { return }
                let bytes = try await command(ctr + ["containers", "info", name])
                let labels = try ROS2HostRuntime.labels(WendyFixtureJSON.object(Data(bytes.utf8)))
                try checkOwner(labels, name: name, app: app)
                let tasks = try ROS2TaskTable.decode(await command(ctr + ["tasks", "ls"]))
                if tasks[name] != nil { _ = try await command(ctr + ["tasks", "delete", "--force", name]) }
                _ = try await command(ctr + ["containers", "delete", name])
            }
        }
        for suffix in ["", "-oci", "-mtls"] {
            await attempt { try await remove(app + suffix, list: docker + ["buildx", "ls", "--format", "{{.Name}}"], delete: docker + ["buildx", "rm"]) }
            let builder = "buildx_buildkit_" + app + suffix + "0"
            await attempt { try await remove(builder, list: docker + ["ps", "-a", "--format", "{{.Names}}"], delete: docker + ["container", "rm", "--force"]) }
            await attempt { try await remove(builder + "_state", list: docker + ["volume", "ls", "-q"], delete: docker + ["volume", "rm"]) }
        }
        for role in ["talker", "listener"] {
            let tag = app + "-" + role + ":latest"
            await attempt { try await remove("localhost:5000/" + tag, list: ctr + ["images", "ls", "-q"], delete: ctr + ["images", "rm"]) }
            await attempt { try await remove(tag, list: docker + ["image", "ls", "--format", "{{.Repository}}:{{.Tag}}"], delete: docker + ["image", "rm"]) }
        }
        await attempt(removeSharedMemory)
        return failures
    }
}

enum ROS2TaskTable {
    struct Task: Equatable { let pid: Int; let state: String }
    static func decode(_ text: String) throws -> [String: Task] {
        let rows = text.split(whereSeparator: \.isNewline).map { $0.split(whereSeparator: \.isWhitespace) }
        guard rows.first == ["TASK", "PID", "STATUS"] else { throw ROS2ServiceProcesses.Invalid("Missing task table header") }
        var tasks: [String: Task] = [:]
        for row in rows.dropFirst() {
            guard row.count == 3, let pid = Int(row[1]), tasks[String(row[0])] == nil else {
                throw ROS2ServiceProcesses.Invalid("Malformed or repeated task")
            }
            tasks[String(row[0])] = Task(pid: pid, state: String(row[2]))
        }
        return tasks
    }
}

extension ROS2HostRuntime {
    #if os(Linux)
        func cleanup() async throws {
            let before = try JSONDecoder().decode(ROS2ResourceInventory.self, from: Data(contentsOf: work.appendingPathComponent(app + "/inventory.json")))
            let failures = await ROS2ResourceCleanup.perform(app: app, command: { try await inspection.command($0) }) {
                let path = "/run/wendy/shm/" + app
                if FileManager.default.fileExists(atPath: path) {
                    let names = try await inspection.command(ROS2ServiceInspection.ctr + ["containers", "ls", "-q"]).split(whereSeparator: \.isNewline)
                    try ROS2ResourceCleanup.checkSharedMemory(remaining: names.map(String.init), app: app)
                    guard rmdir(path) == 0 else { throw POSIXError(.init(rawValue: errno) ?? .EIO) }
                }
            }
            let final = try await inspection.inventory()
            try ROS2ResourceCleanup.checkRestored(before: before, final: final, failures: failures)
        }
    #endif
}
