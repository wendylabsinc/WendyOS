import Foundation
import WendyE2ETesting

extension ROS2HostRuntime {
    static func checkSidecar(_ labels: [String: String], app: String) throws {
        guard [app + "_talker", app + "_listener"].contains(labels["sh.wendy/ros2.anchor.id"] ?? ""),
            labels["sh.wendy/ros2.rmw"] == "rmw_cyclonedds_cpp"
        else { throw ROS2ServiceProcesses.Invalid("Incorrect ROS sidecar owner") }
    }

    #if os(Linux)
        func graphObserver(departed: Bool) async throws -> ROS2GraphObserver {
            let observer = app + "-observer"
            let receipt = work.appendingPathComponent(app + "/observer-process")
            if !departed {
                let sidecar = try await inspection.document(["containers", "info", Self.sidecar])
                try Self.checkSidecar(Self.labels(sidecar), app: app)
                let source = try await inspection.service("talker")
                let variables = ["ROS_DOMAIN_ID", "RMW_IMPLEMENTATION", "ROS_LOCALHOST_ONLY", "CYCLONEDDS_URI"]
                    .compactMap { key in source.environment[key].map { key + "=" + $0 } }
                let script = try String(contentsOf: repo.appendingPathComponent("swift/Scripts/ROS2Graph/observer.py"), encoding: .utf8)
                _ = try await inspection.command(ROS2ServiceInspection.ctr + [
                    "run", "-d", "--null-io", "--label", "e2e.observer=" + app,
                    "--with-ns", "network:/proc/\(source.pid)/ns/net", "--with-ns", "ipc:/proc/\(source.pid)/ns/ipc",
                    source.image, observer, "/usr/bin/env",
                ] + variables + [
                    "/bin/bash", "-c", #"source /opt/ros/humble/setup.bash && exec python3 -c "$1" "$2""#,
                    "_", script, observer.replacingOccurrences(of: "-", with: "_"),
                ])
                let process = try await observerIdentity(observer)
                let fields: [Any] = [process.pid, String(process.birth)]
                try JSONSerialization.data(withJSONObject: fields).write(to: receipt, options: .withoutOverwriting)
            }
            let saved = try JSONDecoder().decode(ROS2PerceptionPeer.self, from: Data(contentsOf: receipt))
            let current = try await observerIdentity(observer)
            guard saved.pid == current.pid, saved.birth == String(current.birth) else {
                throw ROS2ServiceProcesses.Invalid("ROS observer replaced")
            }
            return ROS2GraphObserver(pid: Int(current.pid), startTicks: UInt64(current.birth))
        }

        private func observerIdentity(_ name: String) async throws -> MediaEpisodeFixture.ProcessIdentity {
            let table = try await inspection.command(ROS2ServiceInspection.ctr + ["tasks", "ls"])
            let pid = try ROS2ServiceProcesses.runningPID(name, in: table)
            let info = try await inspection.document(["containers", "info", name])
            guard try Self.labels(info)["e2e.observer"] == app else {
                throw ROS2ServiceProcesses.Invalid("Foreign ROS observer")
            }
            return try MediaEpisodeFixture.identity(pid)
        }
    #endif
}
