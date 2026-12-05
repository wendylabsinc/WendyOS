import Foundation
import Testing
import WendyE2ETesting

@testable import SwiftE2ETestingCLI

@Suite
struct AgentLifetimeCoverageTests {
    @Test(arguments: [false, true])
    func validatesReapedParticipantsAgainstRealCountersAndRejectsFailedCases(binaryUpdate: Bool) throws {
        let f = try GoCoverageFixture(managed: true)
        let collector = GoCoverage(repo: f.repo, run: f.run)
        let replacement = f.run.appendingPathComponent("coverage/update/wendy-agent")
        if binaryUpdate {
            try FileManager.default.createDirectory(at: replacement.deletingLastPathComponent(), withIntermediateDirectories: false)
            try FileManager.default.copyItem(at: f.agent, to: replacement)
            #expect(throws: (any Error).self) {
                try collector.startCapture(control: nil, scenarioAgent: true, binaryUpdate: true)
            }
            _ = try CoverageIO.command([
                "go", "build", "-cover", "-covermode=atomic", "-tags=e2e_coverage",
                "-ldflags=-buildid=wendy-e2e-update", "-o", replacement.path, "./go/cmd/wendy-agent",
            ], cwd: f.repo)
        }
        try collector.startCapture(control: nil, scenarioAgent: true, binaryUpdate: binaryUpdate)
        let directory = "observations/lifecycle/restart"
        let native = try f.native(directory + "/coverage/go")
        var lives: [[String: Any]] = []
        for ordinal in 1...2 {
            let begin = Int64(Date().timeIntervalSince1970 * 1e9)
            let process = Process()
            let binary = binaryUpdate && ordinal == 2 ? replacement : f.agent
            let sha = try CoverageIO.sha256(file: binary)
            process.executableURL = binary
            process.environment = ["GOCOVERDIR": native.path]
            process.standardInput = FileHandle.nullDevice
            process.standardOutput = FileHandle.nullDevice
            try process.run()
            process.waitUntilExit()
            try #require(process.terminationReason == .exit && process.terminationStatus == 0)
            lives.append(["ordinal": ordinal, "pid": Int(process.processIdentifier), "startTicks": UInt64(1),
                          "registeredNs": begin, "reapedNs": Int64(Date().timeIntervalSince1970 * 1e9),
                          "sha256": sha, "reaped": true, "exitStatus": 0])
        }
        try #require(try f.invoke(native, "left") == 0)
        let source = try f.source
        func check(_ rows: [[String: Any]]) throws {
            try WendyE2ECoverage.validateLifetimes(record: ["agentLifetimes": rows], source: source, native: native)
        }
        try check(lives)
        if binaryUpdate {
            var stale = lives
            stale[1]["sha256"] = lives[0]["sha256"]
            #expect(throws: (any Error).self) { try check(stale) }
            var unpinned = source
            unpinned.removeValue(forKey: "agentUpdateBinary")
            #expect(throws: (any Error).self) {
                try WendyE2ECoverage.validateLifetimes(record: ["agentLifetimes": lives], source: unpinned, native: native)
            }
        }
        for (key, value): (String, Any) in [
            ("pid", 1), ("pid", lives[0]["pid"]!), ("sha256", String(repeating: "0",count: 64)),
            ("ordinal", 1), ("reaped", false), ("exitStatus", 9), ("registeredNs", Int64.max)
        ] {
            var changed = lives
            changed[1][key] = value
            #expect(throws: (any Error).self) { try check(changed) }
        }
        #expect(throws: (any Error).self) { try check([lives[0]]) }

        var record = try f.record("lifecycle/restart()", directory: directory)
        record["agentLifetimes"] = lives
        try f.records([record])
        try f.attempt()
        try f.write("run/test-results.xml", #"<testsuite><testcase classname="WendyE2ETests.lifecycle" name="restart()"/></testsuite>"#)
        try #require(try collector.finishCapture(control: nil) == 0)
        try #require(try collector.deriveAttempt() == 0)
        try f.attempt(exit: 1)
        try f.write("run/test-results.xml", #"<testsuite><testcase classname="WendyE2ETests.lifecycle" name="restart()"><failure/></testcase></testsuite>"#)
        #expect(try collector.finishCapture(control: nil) != 0)
        #expect(try collector.deriveAttempt() != 0)
        let summary = try CoverageIO.read(f.run.appendingPathComponent("coverage/summary.json"))
        let results = try #require(summary["tests"] as? [[String: Any]])
        #expect(results.first?["nativeValidated"] as? Bool == false)
        #expect(summary["summary"] == nil)

        let counters = try CoverageIO.files(native, prefix: "covcounters.")
        let pid = try #require(lives[1]["pid"] as? Int)
        let missing = try #require(counters.first { $0.lastPathComponent.components(separatedBy: ".")[2] == String(pid) })
        try FileManager.default.removeItem(at: missing)
        #expect(throws: (any Error).self) { try check(lives) }
    }
}
