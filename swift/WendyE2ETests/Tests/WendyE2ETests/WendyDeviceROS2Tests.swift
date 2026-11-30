import Foundation
import Testing
import WendyE2ETesting

@Suite
struct `'wendy device ros2'` {
    /**
     Follows a talker's messages to its listener. The Humble example shares domain 42
     over loopback with CycloneDDS. The graph connects both nodes on the string topic
     `/chatter`, and a bounded echo returns the same payload seen in the services' logs.
     Removing the app makes both nodes disappear from the original graph.
     */
    @Test(.enabled(if: ProcessInfo.processInfo.environment["WENDY_E2E_MANAGED_ROS2"] == "true"))
    func `traces chatter from a talker to its listener and observes both leave on removal`()
        async throws
    {
        let fixture = ROS2Fixture()
        let scenario = CLIAndAgentScenario(
            before: { cli, agent in try await fixture.prepare(cli, agent: agent) },
            after: { cli, _ in try await fixture.cleanUp(cli) }
        )
        try await scenario.run(authenticated: false) { cli, _ in
            try await fixture.deploy(cli)
            try await fixture.requireNodes(cli)
            let ros = fixture.command + " device ros2"
            let info = try await cli.sh("\(ros) topic info /chatter --json") { result in
                try result.requireSuccess()
                return try JSONDecoder().decode(Topic.self, from: Data(result.stdout.utf8))
            }
            try #require(info.name == "/chatter" && info.types == ["std_msgs/msg/String"])
            try #require(info.publishers == 1 && info.subscribers == 1)
            let graph = try await fixture.output(cli, "\(ros) graph --format dot")
            let edges = graph.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }
            try #require(edges.contains(#""/talker" -> "/listener" [label="/chatter"];"#))

            // timeout returns a failure even if the CLI handles SIGTERM and exits cleanly.
            let echo = try await fixture.output(
                cli,
                "timeout -k 5s 35s \(ros) echo /chatter --count 2"
            )
            let payloads = try Self.chatter(echo)
            try await fixture.requireLogMatch(cli, payloads)
            try await fixture.runtime(cli, "observe")
            try await fixture.remove(cli)
            try await fixture.runtime(cli, "departed")
        }
    }

    private struct Topic: Decodable {
        let name: String
        let types: [String]
        let publishers: Int
        let subscribers: Int
    }

    static func chatter(_ text: String) throws -> [Int] {
        // One ROS YAML scalar and document terminator per message. ROS quotes
        // the string because its colon is followed by a space.
        let lines = text.split(separator: "\n").map(String.init)
        try #require(lines.count == 4 && lines[1] == "---" && lines[3] == "---")
        let sequences = try [lines[0], lines[2]].map { line in
            let match = try #require(line.wholeMatch(of: /^data: 'Hello World: ([0-9]+)'$/))
            return try #require(Int(match.1))
        }
        try #require(sequences[0] < sequences[1])
        return sequences
    }
}
