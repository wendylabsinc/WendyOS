import Foundation
import Testing
import WendyE2ETesting

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import Glibc
#endif

extension ROS2CameraObserver {
    func observePeer(_ phase: ROS2PerceptionPhase) async throws {
        #if os(Linux)
            let name = String(topic.split(separator: "/")[0])
            let peer = try await peerIdentity()
            let sample = URL(fileURLWithPath: "/proc/\(peer.pid)/root/tmp/sample.json")
            func now() throws -> Double {
                var value = timespec()
                guard clock_gettime(CLOCK_MONOTONIC, &value) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                return Double(value.tv_sec) + Double(value.tv_nsec) / 1e9
            }
            let start = try now()
            var window = ROS2PerceptionWindow(name: name, phase: phase, start: start)
            while try now() - start < 40 {
                let bytes: Data?
                do { bytes = try Data(contentsOf: sample) } catch let error as CocoaError
                    where error.code == .fileReadNoSuchFile
                { bytes = nil }
                if let bytes, let pair = try window.observe(bytes, now: now()) {
                    if phase == .departed {
                        try ROS2PerceptionWindow.checkDeparture(
                            pair.last,
                            beforeRemoval: Data(
                                contentsOf: directory.appendingPathComponent("before-remove.json")
                            )
                        )
                    }
                    let current = try await peerIdentity()
                    try #require(current == peer, "Perception peer changed")
                    // Keep the original Humble rows, including unrecognized fields.
                    var receipt = Data("[".utf8)
                    receipt.append(pair.first)
                    receipt.append(contentsOf: ",\n".utf8)
                    receipt.append(pair.last)
                    receipt.append(contentsOf: "]\n".utf8)
                    try receipt.write(
                        to: directory.appendingPathComponent(phase.rawValue + ".json"),
                        options: .withoutOverwriting
                    )
                    return
                }
                try await Task.sleep(for: .milliseconds(150))
            }
            throw ROS2ServiceProcesses.Invalid("No fresh DDS observations for " + phase.rawValue)
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    func requestExposurePhase(_ phase: Int) async throws {
        #if os(Linux)
            let peer = try await peerIdentity()
            let request = URL(fileURLWithPath: "/proc/\(peer.pid)/root/tmp/request-phase")
            try Data(String(phase).utf8).write(to: request, options: .atomic)
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    func readDownloadedBag() async throws {
        #if os(Linux)
            _ = try await peerIdentity()
            let execID = "read-" + UUID().uuidString.lowercased().replacingOccurrences(of: "-", with: "")
            let result = try await cli.run(
                executable: "/usr/bin/env",
                arguments: Self.containerd + [
                    "tasks", "exec", "--exec-id", execID, app + "-observer", "/bin/bash", "-c",
                    #"source /opt/ros/humble/setup.bash && exec python3 /perception/read_bag.py "$1""#,
                    "_", "/download/" + app,
                ],
                timeoutSeconds: 90, requireUTF8: true, recording: .privateCommand
            )
            try result.requireSuccess()
            // The Humble reader prints full image planes. Save them once, as in the original text receipt.
            let output = result.normalizedStdout.trimmingCharacters(in: .whitespacesAndNewlines)
            try Data(output.utf8).write(
                to: directory.appendingPathComponent("reader.stdout"), options: .withoutOverwriting
            )
        #else
            throw CocoaError(.featureUnsupported)
        #endif
    }

    #if os(Linux)
        static let containerd = ["ctr", "--address", "/run/containerd/containerd.sock", "-n", "default"]
        private var app: String { directory.deletingLastPathComponent().lastPathComponent }

        private func peerIdentity() async throws -> MediaEpisodeFixture.ProcessIdentity {
            let identity = try await currentPeerIdentity()
            let receipt = try JSONDecoder().decode(
                ROS2PerceptionPeer.self,
                from: Data(contentsOf: directory.appendingPathComponent("peer-id.json"))
            )
            try #require(
                receipt.pid == identity.pid && receipt.birth == String(identity.birth)
            )
            return identity
        }

        func currentPeerIdentity() async throws -> MediaEpisodeFixture.ProcessIdentity {
            let peer = app + "-observer"
            func ctr(_ args: [String]) async throws -> String {
                let result = try await cli.run(
                    executable: "/usr/bin/env",
                    arguments: Self.containerd + args,
                    timeoutSeconds: 10,
                    requireUTF8: true
                )
                try result.requireSuccess()
                return result.stdout
            }
            let info = try await ctr(["containers", "info", peer])
            let labels = try WendyFixtureJSON.object(Data(info.utf8))["Labels"] as? [String: String]
            try #require(labels?["e2e.observer"] == app, "Foreign perception peer")
            let table = try await ctr(["tasks", "ls"])
            let pid = try Self.runningPID(peer, in: table)
            let identity = try MediaEpisodeFixture.identity(pid)
            try #require(
                try MediaEpisodeFixture.sameFile("/proc/self/ns/net", "/proc/\(pid)/ns/net")
            )
            return identity
        }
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
    #endif
}
