import Foundation
import Testing

@testable import SwiftE2ETestingCLI
@testable import WendyE2ETesting

/// Only the transport/boot observations are stand-ins. Reset and export use the compiled Go hook.
private struct LocalPair: MeshAgentCoverageAdapter {
    let participants: [MeshAgentIdentity]
    let sockets: URL
    var failResetB = false
    var failExportA = false
    var extraFile = false

    func reset(_ agent: MeshAgentIdentity, interval: UUID) throws -> MeshAgentReply {
        if failResetB && agent.role == "B" { throw WendyE2ECoverage.failure("reset B") }
        return try control(agent, interval, "reset", nil)
    }

    func export(
        _ agent: MeshAgentIdentity,
        interval: UUID,
        into staging: URL
    ) throws -> MeshAgentReply {
        if failExportA && agent.role == "A" { throw WendyE2ECoverage.failure("export A") }
        let reply = try control(agent, interval, "export", staging)
        if extraFile { try Data().write(to: staging.appendingPathComponent("exit-counter")) }
        return reply
    }

    private func control(
        _ agent: MeshAgentIdentity,
        _ interval: UUID,
        _ op: String,
        _ dir: URL?
    ) throws -> MeshAgentReply {
        let start = Int64(Date().timeIntervalSince1970 * 1e9)
        let pid = try WendyE2ECoverage.agentControl(
            sockets.appendingPathComponent(agent.role).path,
            operation: op,
            directory: dir?.path ?? ""
        )
        let end = Int64(Date().timeIntervalSince1970 * 1e9)
        var files: [String: MeshNativeFile] = [:]
        if let dir {
            for path in try CoverageIO.files(dir) {
                let data = try Data(contentsOf: path)
                files[path.lastPathComponent] = MeshNativeFile(
                    bytes: data.count,
                    sha256: try CoverageIO.sha256(data)
                )
            }
        }
        return MeshAgentReply(
            before: agent,
            after: agent,
            socketPID: pid,
            interval: interval,
            operation: op,
            startedNs: start,
            finishedNs: end,
            files: files
        )
    }
}

@Suite
struct MeshAgentCoverageTests {
    @Test func explicitExportsSurvivePackingAndRequireBothBootsAndEveryCLI() throws {
        let f = try GoCoverageFixture(managed: true)
        let collector = GoCoverage(repo: f.repo, run: f.run)
        #expect(throws: (any Error).self) {
            try collector.startCapture(control: "foreign", guestAgents: true)
        }
        #expect(throws: (any Error).self) {
            try collector.startCapture(control: nil, scenarioAgent: true, guestAgents: true)
        }
        try collector.startCapture(control: nil, guestAgents: true)
        let source = try f.source
        let sockets = URL(fileURLWithPath: "/tmp/mesh-" + UUID().uuidString)
        try FileManager.default.createDirectory(at: sockets, withIntermediateDirectories: false)
        defer { try? FileManager.default.removeItem(at: sockets) }
        let generation = UUID()
        var agents: [MeshAgentIdentity] = []
        var children: [(Process, Pipe)] = []
        var outputs: [Pipe] = []
        defer {
            for (p, pipe) in children {
                try? pipe.fileHandleForWriting.close()
                p.waitUntilExit()
            }
        }
        for role in ["A", "B"] {
            let p = Process()
            let input = Pipe()
            let output = Pipe()
            p.executableURL = f.agent
            p.environment = [
                "GOCOVERDIR": try f.native("outside/" + role).path,
                "WENDY_E2E_COVERAGE_SOCKET": sockets.appendingPathComponent(role).path,
            ]
            p.standardInput = input
            p.standardOutput = output
            try p.run()
            children.append((p, input))
            outputs.append(output)
            try #require(try GoCoverageFixture.line(output.fileHandleForReading) == "ready")
            agents.append(
                MeshAgentIdentity(
                    role: role,
                    generation: generation,
                    boot: UUID(),
                    channel: try CoverageIO.sha256(Data(role.utf8)),
                    pid: Int(p.processIdentifier),
                    startTicks: 1,
                    executableSHA256: try CoverageIO.sha256(file: f.agent),
                    sourceID: try #require(source["sourceID"] as? String)
                )
            )
        }
        let adapter = LocalPair(participants: agents, sockets: sockets)
        let directory = "observations/wendy-net-peer-tests/mesh"
        let native = try f.native(directory + "/coverage/go")
        var row = try f.record(WendyE2ECoverage.meshCase, directory: directory)
        var partial = row
        var faulty = adapter
        faulty.failResetB = true
        #expect(throws: (any Error).self) {
            try WendyE2ECoverage.resetMesh(faulty, source: source, record: &partial)
        }
        #expect((partial["guestResets"] as? [Any])?.count == 1)
        try WendyE2ECoverage.resetMesh(adapter, source: source, record: &row)
        for (i, request) in ["left", "right"].enumerated() {
            try children[i].1.fileHandleForWriting.write(contentsOf: Data((request + "\n").utf8))
            try #require(
                try GoCoverageFixture.line(outputs[i].fileHandleForReading) == String(i + 1)
            )
        }
        try #require(try f.invoke(native, "left") == 0)
        row["cliInvocations"] = 1

        faulty = adapter
        faulty.failExportA = true
        let scratch = try f.native("partial/go")
        partial = row
        #expect(throws: (any Error).self) {
            try WendyE2ECoverage.exportMesh(faulty, native: scratch, record: &partial)
        }
        // B was still contacted and drained.
        #expect((partial["guestExports"] as? [Any])?.count == 1)
        faulty.extraFile = true
        #expect(throws: (any Error).self) {
            try WendyE2ECoverage.exportMesh(faulty, native: scratch, record: &partial)
        }

        try WendyE2ECoverage.exportMesh(adapter, native: native, record: &row)
        func validate(_ r: [String: Any]) throws {
            try WendyE2ECoverage.validateMesh(record: r, source: source, native: native)
        }
        try validate(row)
        let exports = try #require(row["guestExports"] as? [[String: Any]])
        // Independently derive each process profile before exercising PID-namespace collisions.
        func blocks(_ profile: URL) throws -> Set<String> {
            let lines = try String(contentsOf: profile, encoding: .utf8).split(separator: "\n")
                .dropFirst()
            return Set(
                try lines.map { try GoCoverageBlock(String($0)) }.filter { $0.count > 0 }.map(
                    \.location
                )
            )
        }
        var weights: [String: Int] = [:]
        var hits = Set<String>()
        var individual = [Set<String>]()
        for counter in try CoverageIO.files(native, prefix: "covcounters.") {
            let isolated = try f.native("independent/" + counter.lastPathComponent)
            let meta = native.appendingPathComponent(
                "covmeta." + counter.lastPathComponent.components(separatedBy: ".")[1]
            )
            for file in [counter, meta] {
                try FileManager.default.copyItem(
                    at: file,
                    to: isolated.appendingPathComponent(file.lastPathComponent)
                )
            }
            _ = try GoCoverage.profile([isolated], destination: isolated, source: source)
            let profile = isolated.appendingPathComponent("coverage.out")
            for (coordinate, weight) in try CLIOnlyCoverage.blockMap(profile) {
                try #require(weights[coordinate] == nil || weights[coordinate] == weight)
                weights[coordinate] = weight
            }
            let measured = try blocks(profile)
            hits.formUnion(measured)
            if agents.contains(where: {
                counter.lastPathComponent.components(separatedBy: ".")[2] == String($0.pid)
            }) {
                individual.append(measured)
            }
        }
        try #require(
            individual.count == 2 && !individual[0].subtracting(individual[1]).isEmpty
                && !individual[1].subtracting(individual[0]).isEmpty
        )
        for (key, value): (String, Any) in [
            ("boot", UUID().uuidString), ("generation", UUID().uuidString),
            ("channel", agents[1].channel),
            ("startTicks", 2), ("pid", agents[1].pid),
            ("sourceID", String(repeating: "1", count: 64)),
            ("executableSHA256", String(repeating: "2", count: 64)), ("role", "B"),
        ] {
            var changed = exports
            var after = try #require(exports[0]["after"] as? [String: Any])
            after[key] = value
            changed[0]["after"] = after
            var bad = row
            bad["guestExports"] = changed
            #expect(throws: (any Error).self) { try validate(bad) }
        }
        var bad = row
        bad["guestExports"] = [exports[0]]
        #expect(throws: (any Error).self) { try validate(bad) }
        bad["guestExports"] = [exports[0], exports[0]]
        #expect(throws: (any Error).self) { try validate(bad) }

        // Model independent PID namespaces using real native bytes in the scratch fixture.
        // Assign both guest counter basenames the runner CLI's PID. Only this test renames files.
        let marker = try #require(CoverageIO.files(native, prefix: "invocation.").first)
        let cliPID = try #require(Int(marker.lastPathComponent.components(separatedBy: ".")[1]))
        let cliCounter = try #require(
            CoverageIO.files(native, prefix: "covcounters.").first {
                $0.lastPathComponent.components(separatedBy: ".")[2] == String(cliPID)
            }
        )
        var samePID = row
        for key in ["guestResets", "guestExports"] {
            var rows = try #require(row[key] as? [[String: Any]])
            for i in rows.indices {
                for bracket in ["before", "after"] {
                    var id = try #require(rows[i][bracket] as? [String: Any])
                    id["pid"] = cliPID
                    rows[i][bracket] = id
                }
                rows[i]["socketPID"] = cliPID
                if key == "guestExports" {
                    var files = try #require(rows[i]["files"] as? [String: Any])
                    let old = try #require(files.keys.first { $0.hasPrefix("covcounters.") })
                    var parts = old.components(separatedBy: ".")
                    parts[2] = String(cliPID)
                    let new = parts.joined(separator: ".")
                    files[new] = files.removeValue(forKey: old)
                    try FileManager.default.moveItem(
                        at: native.appendingPathComponent(old),
                        to: native.appendingPathComponent(new)
                    )
                    rows[i]["files"] = files
                }
            }
            samePID[key] = rows
        }
        try validate(samePID)
        try FileManager.default.moveItem(
            at: cliCounter,
            to: scratch.appendingPathComponent("missing-cli")
        )
        #expect(throws: (any Error).self) { try validate(samePID) }
        try FileManager.default.moveItem(
            at: scratch.appendingPathComponent("missing-cli"),
            to: cliCounter
        )

        var collision = try #require(samePID["guestExports"] as? [[String: Any]])
        for key in ["files", "startedNs", "finishedNs"] { collision[1][key] = collision[0][key] }
        bad = samePID
        bad["guestExports"] = collision
        #expect(throws: (any Error).self) { try validate(bad) }
        let file = try #require(
            CoverageIO.files(native, prefix: "covcounters.").first { $0 != cliCounter }
        )
        let original = try Data(contentsOf: file)
        try Data(original.reversed()).write(to: file)
        #expect(throws: (any Error).self) { try validate(samePID) }
        try original.write(to: file)

        try f.records([samePID])
        try f.attempt()
        let xml =
            #"<testsuite><testcase classname="WendyNetPeerTests" name="forwards to a discovered Wendy Net publisher and withdraws it while the peer survives()">"#
        try f.write("run/test-results.xml", xml + "</testcase></testsuite>")
        try #require(try collector.finishCapture(control: nil) == 0)
        try #require(try collector.deriveAttempt(perTest: true) == 0)
        let combined = f.run.appendingPathComponent("coverage/coverage.out")
        #expect(try CLIOnlyCoverage.blockMap(combined) == weights)
        #expect(try blocks(combined) == hits)
        try GoCoverage.pack(run: f.run)
        _ = try GoCoverage.unpackNativeArchive(run: f.run, into: f.run)
        try validate(samePID)
        try f.attempt(exit: 1)
        try f.write("run/test-results.xml", xml + "<failure/></testcase></testsuite>")
        #expect(try collector.finishCapture(control: nil) != 0)
        #expect(try collector.deriveAttempt() != 0)
        #expect(!CoverageIO.exists(f.run.appendingPathComponent("coverage/coverage.out")))
    }
}
