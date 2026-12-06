import Foundation
import Testing

struct ROS2GraphObserverTests {
    private let daemon = "/_ros2cli_daemon_42_0123456789abcdef0123456789abcdef"

    private func sample(_ stamp: Double, _ names: [String]) throws -> ROS2GraphSample {
        try JSONDecoder().decode(
            ROS2GraphSample.self,
            from: JSONSerialization.data(withJSONObject: [stamp, names])
        )
    }

    @Test func presenceRequiresCachedDaemonAndBothPeers() throws {
        var window = ROS2GraphWindow(daemon: daemon, departed: false, start: 5)
        func accepts(_ sample: ROS2GraphSample?, at now: Double) -> Bool {
            window.accepts(sample, at: now)
        }
        let all = [daemon, "/talker", "/listener"]
        #expect(!accepts(try sample(4.9, all), at: 5))
        #expect(!accepts(try sample(5.1, all), at: 5))
        #expect(!accepts(try sample(5, all), at: 6))
        #expect(!accepts(try sample(6, ["/talker", "/listener"]), at: 6))
        #expect(!accepts(try sample(6, [daemon, "/listener"]), at: 6))
        #expect(accepts(try sample(6, all), at: 6))
    }

    @Test func departureRequiresThreeContinuousSecondsFromSameDaemon() throws {
        var window = ROS2GraphWindow(daemon: daemon, departed: true, start: 0)
        func accepts(_ sample: ROS2GraphSample?, at now: Double) -> Bool {
            window.accepts(sample, at: now)
        }
        for t in stride(from: 0.0, through: 2.5, by: 0.5) {
            #expect(!accepts(try sample(t, [daemon]), at: t))
        }
        #expect(!accepts(nil, at: 2.6))
        #expect(!accepts(try sample(3, [daemon, "/talker"]), at: 3))
        #expect(!accepts(try sample(3.1, [daemon]), at: 3.1))
        for t in stride(from: 5.0, to: 8, by: 0.5) {
            #expect(!accepts(try sample(t, [daemon]), at: t))
        }
        #expect(accepts(try sample(8, [daemon]), at: 8))
    }

    @Test func daemonGraphRequiresOneWellFormedDaemonForTheRequestedDomain() throws {
        let daemon = "/_ros2cli_daemon_42_0123456789abcdef0123456789abcdef"
        let parsed = try ROS2DaemonGraph.parse("\(daemon)\n/listener\n/talker\n")
        #expect(parsed.daemon == daemon)
        #expect(Set(parsed.nodes) == [daemon, "/listener", "/talker"])

        for invalid in [
            "",
            "talker\n\(daemon)",
            "/_ros2cli_daemon_7_0123456789abcdef0123456789abcdef\n/talker",
            "/_ros2cli_daemon_42_short\n/talker",
            "\(daemon)\n\(daemon)",
            "\(daemon)\n/_ros2cli_node_list_42_ephemeral\n/talker",
        ] {
            #expect(throws: ROS2ServiceProcesses.Invalid.self) {
                try ROS2DaemonGraph.parse(invalid)
            }
        }
    }
}
