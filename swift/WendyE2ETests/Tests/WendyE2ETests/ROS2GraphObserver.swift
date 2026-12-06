import Foundation

#if os(Linux)
    #if canImport(CDispatch)
        import CDispatch
    #endif
    import CLocalChatPlatform
    import Glibc
#endif

/// A point-in-time node list returned by the normal cached Humble ROS CLI daemon.
struct ROS2GraphSample: Decodable {
    let stamp: Double
    let nodes: [String]

    init(stamp: Double, nodes: [String]) {
        self.stamp = stamp
        self.nodes = nodes
    }

    init(from decoder: any Decoder) throws {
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
    let daemon: String
    let departed: Bool
    let start: Double
    private var since: Double?
    private var previous: Double?

    init(daemon: String, departed: Bool, start: Double) {
        self.daemon = daemon
        self.departed = departed
        self.start = start
    }

    mutating func accepts(_ sample: ROS2GraphSample?, at now: Double) -> Bool {
        guard let sample, sample.stamp >= start, sample.stamp <= now, now - sample.stamp < 1,
            sample.nodes.contains(daemon)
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

struct ROS2CLIObserverState {
    let pid: Int32
    let birth: UInt64
    let environment: [String: String]
    let daemon: String?
}
