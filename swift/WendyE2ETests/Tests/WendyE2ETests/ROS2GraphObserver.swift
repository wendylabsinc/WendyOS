import Foundation

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CLocalChatPlatform
    import Glibc
#endif

/// The independent Humble participant atomically publishes [CLOCK_MONOTONIC seconds, node names].
struct ROS2GraphSample: Decodable {
    let stamp: Double
    let nodes: [String]

    init(stamp: Double, nodes: [String]) {
        self.stamp = stamp
        self.nodes = nodes
    }

    init(from decoder: Decoder) throws {
        var row = try decoder.unkeyedContainer()
        stamp = try row.decode(Double.self)
        nodes = try row.decode([String].self)
        guard row.isAtEnd else { throw CocoaError(.coderReadCorrupt) }
    }
}

/// A normal `ros2 node list --all` result served by one persistent Humble CLI daemon.
struct ROS2DaemonGraph {
    let daemon: String
    let nodes: [String]

    static func parse(_ output: String, domain: Int = 42) throws -> Self {
        let nodes = output.split(whereSeparator: \.isNewline).map(String.init)
        guard !nodes.isEmpty, nodes.allSatisfy({ $0.hasPrefix("/") }) else {
            throw ROS2ServiceProcesses.Invalid("Malformed ROS node-list output")
        }
        let prefix = "/_ros2cli_daemon_\(domain)_"
        let daemons = nodes.filter { $0.hasPrefix(prefix) }
        guard daemons.count == 1, let daemon = daemons.first else {
            throw ROS2ServiceProcesses.Invalid("Expected one ROS CLI daemon for domain \(domain)")
        }
        let uuid = daemon.dropFirst(prefix.count)
        guard uuid.count == 32, uuid.allSatisfy({ $0.isHexDigit && !$0.isUppercase }) else {
            throw ROS2ServiceProcesses.Invalid("Malformed ROS CLI daemon identity")
        }
        guard nodes.filter({ $0.hasPrefix("/_ros2cli_") }) == [daemon] else {
            throw ROS2ServiceProcesses.Invalid("Unexpected transient ROS CLI participant")
        }
        return Self(daemon: daemon, nodes: nodes)
    }
}

struct ROS2GraphWindow {
    let observer: String
    let departed: Bool
    let start: Double
    private var since: Double?
    private var previous: Double?

    init(observer: String, departed: Bool, start: Double) {
        self.observer = observer
        self.departed = departed
        self.start = start
    }

    mutating func accepts(_ sample: ROS2GraphSample?, at now: Double) -> Bool {
        guard let sample, sample.stamp >= start, sample.stamp <= now, now - sample.stamp < 1,
            sample.nodes.contains(observer)
        else {
            since = nil
            return false
        }
        let talker = sample.nodes.contains("/talker")
        let listener = sample.nodes.contains("/listener")
        guard departed else { return talker && listener }
        guard !talker && !listener else {
            since = nil
            return false
        }
        if let previous, sample.stamp < previous || sample.stamp - previous >= 1 { since = nil }
        previous = sample.stamp
        let first = since ?? sample.stamp
        since = first
        return sample.stamp - first >= 3
    }
}

#if os(Linux)
    struct ROS2GraphObserver: Decodable {
        let pid: Int
        let startTicks: UInt64

        func wait(for name: String, departed: Bool, recorder: String?) async throws {
            func now() throws -> Double {
                var value = timespec()
                guard clock_gettime(CLOCK_MONOTONIC, &value) == 0 else {
                    throw POSIXError(.init(rawValue: errno) ?? .EIO)
                }
                return Double(value.tv_sec) + Double(value.tv_nsec) / 1e9
            }
            let start = try now()
            var window = ROS2GraphWindow(observer: name, departed: departed, start: start)
            let graph = URL(fileURLWithPath: "/proc/\(pid)/root/tmp/graph.json")
            while try now() - start < 35 {
                guard pid > 1, try HTTPAppFixture.taskStartTicks(pid) == startTicks else {
                    throw CocoaError(
                        .fileReadUnknown,
                        userInfo: [NSLocalizedDescriptionKey: "ROS observer process changed"]
                    )
                }
                var data: Data?
                do { data = try Data(contentsOf: graph) } catch let e as CocoaError
                    where e.code == .fileReadNoSuchFile
                {}
                let sample = try data.map {
                    try JSONDecoder().decode(ROS2GraphSample.self, from: $0)
                }
                if window.accepts(sample, at: try now()), let data, let sample {
                    if let recorder {
                        let file = departed ? "departed-graph.json" : "present-graph.json"
                        try data.write(
                            to: URL(fileURLWithPath: recorder).appendingPathComponent(file),
                            options: .withoutOverwriting
                        )
                    }
                    print("observer pid \(pid), sample \(sample.stamp), nodes \(sample.nodes)")
                    return
                }
                try await Task.sleep(for: .milliseconds(200))
            }
            throw CocoaError(
                .fileReadUnknown,
                userInfo: [
                    NSLocalizedDescriptionKey:
                        "Timed out waiting for the ROS graph at \(graph.path)"
                ]
            )
        }
    }
#endif
